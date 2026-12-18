package eventsub

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Минимальный WebSocket-клиент по RFC 6455 — перенос из спайка,
// проверенного против реального wss://eventsub.wss.twitch.tv.
// Достаточен для чтения текстовых сообщений и прозрачной обработки
// control-фреймов (ping/pong/close), не претендует на универсальность.
// Собирает фрагментированные (multi-frame) сообщения по FIN-биту (см.
// readMessage): EventSub-пейлоады почти всегда укладываются в один
// фрейм, но протокол этого не гарантирует. Расширения (RSV-биты) не
// согласуются и не принимаются.

const wsMagicGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opText         = 0x1
	opContinuation = 0x0
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xa
)

// pongWriteTimeout — дедлайн на отправку Pong-ответа. Если сеть
// настолько плоха, что даже несколько байт Pong не уходят за это
// время, соединение всё равно не жилец — лучше сразу считать его
// оборванным, чем зависнуть в writeFrame навсегда.
const pongWriteTimeout = 10 * time.Second

// Потолки на размер входящих данных. Длина кадра приходит от сервера в
// 64-битном поле, и без проверки её значение шло бы прямо в make():
// повреждённый поток или враждебный прокси заставили бы процесс упасть с
// паникой (или съесть всю память на слабой машине). Настоящие сообщения
// EventSub — единицы-десятки килобайт, так что мегабайт с огромным
// запасом; превышение — это ошибка соединения, после которой Hub
// штатно переподключается.
const (
	// maxFramePayload — потолок на тело одного кадра.
	maxFramePayload = 1 << 20
	// maxMessageSize — потолок на сумму фрагментов одного сообщения.
	maxMessageSize = 1 << 20
)

// performHandshake выполняет HTTP Upgrade к WebSocket поверх уже
// открытого соединения (обычно TLS). host — значение заголовка Host
// (с портом, если он не стандартный).
func performHandshake(conn io.Writer, br *bufio.Reader, host, path string) error {
	key, err := randomWebSocketKey()
	if err != nil {
		return err
	}

	req, err := http.NewRequest("GET", "https://"+host+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")

	if err := req.Write(conn); err != nil {
		return err
	}

	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}

	// RFC 6455 §4.1: без этих заголовков ответ 101 — не WebSocket
	// (например, прокси, который сам ответил на Upgrade).
	if !headerHasToken(resp.Header, "Upgrade", "websocket") {
		return fmt.Errorf("в ответе нет Upgrade: websocket (%q)", resp.Header.Get("Upgrade"))
	}
	if !headerHasToken(resp.Header, "Connection", "upgrade") {
		return fmt.Errorf("в ответе нет Connection: Upgrade (%q)", resp.Header.Get("Connection"))
	}

	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != computeAcceptKey(key) {
		return fmt.Errorf("Sec-WebSocket-Accept mismatch")
	}

	return nil
}

// headerHasToken — есть ли в заголовке name (список через запятую, в
// любом числе строк) значение token без учёта регистра.
func headerHasToken(h http.Header, name, token string) bool {
	for _, line := range h[http.CanonicalHeaderKey(name)] {
		for _, v := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(v), token) {
				return true
			}
		}
	}
	return false
}

type wsFrame struct {
	opcode  byte
	fin     bool
	payload []byte
}

// readFrame читает один кадр. Заголовок разбирается через Peek/Discard
// прямо из буфера bufio.Reader, без отдельных аллокаций на каждый кадр.
func readFrame(r *bufio.Reader) (wsFrame, error) {
	head, err := r.Peek(2)
	if err != nil {
		return wsFrame{}, peekErr(err)
	}
	b0, b1 := head[0], head[1]
	if _, err := r.Discard(2); err != nil {
		return wsFrame{}, err
	}

	fin := b0&0x80 != 0
	opcode := b0 & 0x0f

	// Расширений мы не согласуем, значит RSV1-3 обязаны быть нулевыми
	// (RFC 6455 §5.2).
	if b0&0x70 != 0 {
		return wsFrame{}, fmt.Errorf("ненулевые RSV-биты в кадре: 0x%02x", b0&0x70)
	}

	if b1&0x80 != 0 {
		return wsFrame{}, errors.New("сервер прислал замаскированный фрейм")
	}

	length := uint64(b1 & 0x7f)

	// Control-фреймы (close/ping/pong) не фрагментируются и несут не
	// больше 125 байт (RFC 6455 §5.5).
	if opcode&0x8 != 0 {
		if !fin {
			return wsFrame{}, fmt.Errorf("фрагментированный control-фрейм (opcode %d)", opcode)
		}
		if length > 125 {
			return wsFrame{}, fmt.Errorf("control-фрейм длиннее 125 байт (opcode %d)", opcode)
		}
	}

	switch length {
	case 126:
		ext, err := r.Peek(2)
		if err != nil {
			return wsFrame{}, peekErr(err)
		}
		length = uint64(binary.BigEndian.Uint16(ext))
		if _, err := r.Discard(2); err != nil {
			return wsFrame{}, err
		}
	case 127:
		ext, err := r.Peek(8)
		if err != nil {
			return wsFrame{}, peekErr(err)
		}
		// Длина сравнивается как uint64: значение от 2^63 после перехода
		// к знаковому типу стало бы отрицательным и проскочило бы проверку.
		length = binary.BigEndian.Uint64(ext)
		if _, err := r.Discard(8); err != nil {
			return wsFrame{}, err
		}
	}

	if length > maxFramePayload {
		return wsFrame{}, fmt.Errorf("слишком большой фрейм: %d байт (лимит %d)", length, maxFramePayload)
	}

	payload := make([]byte, int(length))
	if _, err := io.ReadFull(r, payload); err != nil {
		return wsFrame{}, err
	}

	return wsFrame{opcode: opcode, fin: fin, payload: payload}, nil
}

// peekErr уточняет ошибку Peek: ErrBufferFull тут означает слишком
// маленький буфер bufio.Reader, а не что-то не так с потоком.
func peekErr(err error) error {
	if err == bufio.ErrBufferFull {
		return errors.New("буфер чтения меньше заголовка кадра")
	}
	return err
}

// writeFrame отправляет один замаскированный кадр (клиент обязан
// маскировать всё, RFC 6455 §5.3). Заголовок и тело собираются в один
// буфер и уходят одной записью.
func writeFrame(w io.Writer, opcode byte, payload []byte) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}

	length := len(payload)
	buf := make([]byte, 0, 14+length)
	buf = append(buf, 0x80|opcode)
	switch {
	case length <= 125:
		buf = append(buf, 0x80|byte(length))
	case length <= 65535:
		buf = append(buf, 0x80|126, byte(length>>8), byte(length))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(length))
		buf = append(buf, 0x80|127)
		buf = append(buf, ext[:]...)
	}
	buf = append(buf, mask[:]...)

	for i, b := range payload {
		buf = append(buf, b^mask[i%4])
	}

	_, err := w.Write(buf)
	return err
}

// closeError — сервер закрыл соединение close-фреймом. code — код
// закрытия (0, если сервер его не прислал), reason — текст из кадра.
type closeError struct {
	code   int
	reason string
}

// twitchCloseReasons — коды закрытия EventSub из документации Twitch.
var twitchCloseReasons = map[int]string{
	4000: "внутренняя ошибка сервера",
	4001: "клиент отправил данные",
	4002: "клиент не ответил на ping",
	4003: "соединение не используется (нет подписок)",
	4004: "истекло время на переподключение",
	4005: "сетевой таймаут",
	4006: "сетевая ошибка",
	4007: "неверный reconnect_url",
}

func (e *closeError) Error() string {
	if e.code == 0 {
		return "сервер закрыл соединение"
	}
	msg := fmt.Sprintf("сервер закрыл соединение: код %d", e.code)
	if known, ok := twitchCloseReasons[e.code]; ok {
		msg += " (" + known + ")"
	}
	if e.reason != "" {
		msg += ": " + e.reason
	}
	return msg
}

// parseClosePayload разбирает тело close-фрейма: два байта кода и
// необязательный текст (RFC 6455 §5.5.1).
func parseClosePayload(payload []byte) *closeError {
	if len(payload) < 2 {
		return &closeError{}
	}
	return &closeError{
		code:   int(binary.BigEndian.Uint16(payload[:2])),
		reason: string(payload[2:]),
	}
}

// readMessage читает фреймы, пока не соберёт полное текстовое
// сообщение, прозрачно отвечая Pong на Ping по пути и склеивая
// фрагментированные (multi-frame) сообщения по FIN-биту. Control-фреймы
// (ping/pong/close) по RFC 6455 §5.4 разрешено присылать МЕЖДУ
// фрагментами одного сообщения — они никогда сами не фрагментируются
// (это проверяет readFrame), и цикл ниже не путает их с продолжением
// данных. conn — net.Conn, а не просто io.Writer: нужен
// SetWriteDeadline на случай, если сеть жива ровно настолько, чтобы
// TCP-запись не вернула ошибку сразу, но недостаточно, чтобы данные
// реально ушли.
//
// Возвращённый срез принадлежит вызывающему: для сообщения из одного
// кадра это тело кадра без лишнего копирования.
func readMessage(r *bufio.Reader, conn net.Conn) ([]byte, error) {
	var (
		fragmented bool   // собираем ли сейчас multi-frame сообщение
		buf        []byte // уже полученные фрагменты текущего сообщения
	)

	for {
		f, err := readFrame(r)
		if err != nil {
			return nil, err
		}

		switch f.opcode {
		case opText:
			if fragmented {
				return nil, errors.New("новый текстовый фрейм посреди незавершённого сообщения")
			}
			if f.fin {
				return f.payload, nil
			}
			fragmented = true
			buf = append(buf, f.payload...)

		case opContinuation:
			if !fragmented {
				return nil, errors.New("continuation-фрейм без начатого сообщения")
			}
			if len(buf)+len(f.payload) > maxMessageSize {
				return nil, fmt.Errorf("слишком большое сообщение: больше %d байт", maxMessageSize)
			}
			buf = append(buf, f.payload...)
			if f.fin {
				return buf, nil
			}

		case opPing:
			if err := conn.SetWriteDeadline(time.Now().Add(pongWriteTimeout)); err != nil {
				return nil, fmt.Errorf("set pong deadline: %v", err)
			}
			if err := writeFrame(conn, opPong, f.payload); err != nil {
				return nil, fmt.Errorf("send pong: %v", err)
			}
		case opPong:
			// сервер не обязан слать pong в ответ на наш — игнорируем.
		case opClose:
			// Отвечаем Close-фреймом с тем же кодом (RFC 6455 §5.5.1) —
			// best-effort, ошибку игнорируем: соединение и так сейчас
			// закрываем.
			ce := parseClosePayload(f.payload)
			var reply []byte
			if ce.code != 0 {
				reply = f.payload[:2]
			}
			_ = conn.SetWriteDeadline(time.Now().Add(pongWriteTimeout))
			_ = writeFrame(conn, opClose, reply)
			return nil, ce
		default:
			return nil, fmt.Errorf("неожиданный opcode: %d", f.opcode)
		}
	}
}

func randomWebSocketKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + wsMagicGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
