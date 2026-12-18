package eventsub

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// serverFrame собирает кадр так, как его шлёт сервер: без маски.
func serverFrame(op byte, fin bool, payload []byte) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	h := []byte{b0}
	n := len(payload)
	switch {
	case n <= 125:
		h = append(h, byte(n))
	case n <= 65535:
		h = append(h, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		h = append(h, 127)
		h = append(h, ext[:]...)
	}
	return append(h, payload...)
}

// decodeClientFrame разбирает кадр клиента и снимает маску.
func decodeClientFrame(r io.Reader) (op byte, fin bool, payload []byte, err error) {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, false, nil, err
	}
	if head[1]&0x80 == 0 {
		return 0, false, nil, fmt.Errorf("клиентский кадр без маски")
	}
	n := uint64(head[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, false, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, false, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return 0, false, nil, err
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, false, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return head[0] & 0x0f, head[0]&0x80 != 0, payload, nil
}

func readFrameFrom(raw []byte) (wsFrame, error) {
	return readFrame(bufio.NewReader(bytes.NewReader(raw)))
}

func TestReadFrameExtendedLengths(t *testing.T) {
	for _, n := range []int{0, 125, 126, 200, 65535, 65536, 70000} {
		payload := bytes.Repeat([]byte{'x'}, n)
		f, err := readFrameFrom(serverFrame(opText, true, payload))
		if err != nil {
			t.Fatalf("длина %d: %v", n, err)
		}
		if !f.fin || f.opcode != opText || len(f.payload) != n {
			t.Fatalf("длина %d: %+v", n, f)
		}
	}
}

func TestReadFrameLengthLimits(t *testing.T) {
	over := make([]byte, 10)
	over[0], over[1] = 0x81, 127
	binary.BigEndian.PutUint64(over[2:], maxFramePayload+1)
	if _, err := readFrameFrom(over); err == nil {
		t.Fatal("кадр больше 1 МиБ принят")
	}

	huge := make([]byte, 10)
	huge[0], huge[1] = 0x81, 127
	binary.BigEndian.PutUint64(huge[2:], 1<<63)
	if _, err := readFrameFrom(huge); err == nil {
		t.Fatal("длина 2^63 принята")
	}
}

func TestReadFrameRejectsRSV(t *testing.T) {
	for _, bit := range []byte{0x40, 0x20, 0x10} {
		raw := serverFrame(opText, true, []byte("hi"))
		raw[0] |= bit
		if _, err := readFrameFrom(raw); err == nil {
			t.Fatalf("RSV-бит 0x%02x принят", bit)
		}
	}
}

func TestReadFrameControlRules(t *testing.T) {
	if _, err := readFrameFrom(serverFrame(opPing, true, make([]byte, 126))); err == nil {
		t.Fatal("ping длиннее 125 байт принят")
	}
	if _, err := readFrameFrom(serverFrame(opPing, false, []byte("x"))); err == nil {
		t.Fatal("ping с FIN=0 принят")
	}
	if _, err := readFrameFrom(serverFrame(opClose, true, make([]byte, 125))); err != nil {
		t.Fatalf("close из 125 байт отвергнут: %v", err)
	}
}

func TestReadFrameRejectsMasked(t *testing.T) {
	raw := serverFrame(opText, true, nil)
	raw[1] |= 0x80
	if _, err := readFrameFrom(append(raw, 0, 0, 0, 0)); err == nil {
		t.Fatal("замаскированный кадр сервера принят")
	}
}

// pipeReadMessage запускает readMessage на клиентской стороне net.Pipe;
// write — сценарий сервера. Всё, что клиент пишет в ответ, возвращается
// уже без маски в виде "opcode:тело".
func pipeReadMessage(t *testing.T, write func(s net.Conn)) ([]byte, []string, error) {
	t.Helper()
	c, s := net.Pipe()
	defer c.Close()
	defer s.Close()

	replies := make(chan string, 10)
	go func() {
		br := bufio.NewReader(s)
		for {
			s.SetReadDeadline(time.Now().Add(2 * time.Second))
			op, _, p, err := decodeClientFrame(br)
			if err != nil {
				close(replies)
				return
			}
			replies <- fmt.Sprintf("%d:%s", op, p)
		}
	}()
	go write(s)

	msg, err := readMessage(bufio.NewReader(c), c)
	c.Close()
	var got []string
	for r := range replies {
		got = append(got, r)
	}
	return msg, got, err
}

func TestReadMessageAssemblesFragmentsWithPing(t *testing.T) {
	msg, replies, err := pipeReadMessage(t, func(s net.Conn) {
		s.Write(serverFrame(opText, false, []byte("при")))
		s.Write(serverFrame(opPing, true, []byte("p1")))
		s.Write(serverFrame(opContinuation, false, []byte("в")))
		s.Write(serverFrame(opContinuation, true, []byte("ет")))
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "привет" {
		t.Fatalf("собрано %q", msg)
	}
	if len(replies) != 1 || replies[0] != fmt.Sprintf("%d:p1", opPong) {
		t.Fatalf("ответы клиента: %q", replies)
	}
}

func TestReadMessageContinuationWithoutStart(t *testing.T) {
	_, _, err := pipeReadMessage(t, func(s net.Conn) {
		s.Write(serverFrame(opContinuation, true, []byte("x")))
	})
	if err == nil {
		t.Fatal("continuation без начала принят")
	}
}

func TestReadMessageFragmentsLimit(t *testing.T) {
	_, _, err := pipeReadMessage(t, func(s net.Conn) {
		chunk := make([]byte, maxFramePayload/2+1)
		s.Write(serverFrame(opText, false, chunk))
		s.Write(serverFrame(opContinuation, true, chunk))
	})
	if err == nil || !strings.Contains(err.Error(), "слишком большое") {
		t.Fatalf("сумма фрагментов больше 1 МиБ: %v", err)
	}
}

func TestReadMessageCloseCode(t *testing.T) {
	payload := []byte{0x0f, 0xa3} // 4003
	payload = append(payload, "connection unused"...)
	_, replies, err := pipeReadMessage(t, func(s net.Conn) {
		s.Write(serverFrame(opClose, true, payload))
	})
	ce, ok := err.(*closeError)
	if !ok {
		t.Fatalf("ошибка %T %v, ожидали closeError", err, err)
	}
	if ce.code != 4003 || ce.reason != "connection unused" {
		t.Fatalf("%+v", ce)
	}
	if !strings.Contains(err.Error(), "4003") || !strings.Contains(err.Error(), "connection unused") {
		t.Fatalf("текст ошибки без кода и причины: %v", err)
	}
	// Ответный close с тем же кодом.
	if len(replies) != 1 || replies[0] != fmt.Sprintf("%d:%s", opClose, payload[:2]) {
		t.Fatalf("ответ клиента: %q", replies)
	}
}

func TestWriteFrameMasks(t *testing.T) {
	for _, n := range []int{0, 5, 125, 126, 65535, 65536} {
		payload := bytes.Repeat([]byte{0xAB}, n)
		var buf bytes.Buffer
		if err := writeFrame(&buf, opPong, payload); err != nil {
			t.Fatal(err)
		}
		raw := buf.Bytes()
		if raw[0] != 0x80|opPong {
			t.Fatalf("длина %d: первый байт 0x%02x", n, raw[0])
		}
		op, fin, got, err := decodeClientFrame(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if op != opPong || !fin || !bytes.Equal(got, payload) {
			t.Fatalf("длина %d: op=%d fin=%v тело не совпало", n, op, fin)
		}
	}
}

func TestComputeAcceptKeyRFCExample(t *testing.T) {
	// Пример из RFC 6455 §1.3.
	if got := computeAcceptKey("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("got %s", got)
	}
}

// handshakeWith прогоняет performHandshake против сервера, который
// отвечает 101 с заданными заголовками (Accept подставляется верный).
func handshakeWith(t *testing.T, headers string) error {
	t.Helper()
	c, s := net.Pipe()
	defer c.Close()
	defer s.Close()
	go func() {
		req, err := http.ReadRequest(bufio.NewReader(s))
		if err != nil {
			return
		}
		accept := computeAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
		fmt.Fprintf(s, "HTTP/1.1 101 Switching Protocols\r\n%sSec-WebSocket-Accept: %s\r\n\r\n", headers, accept)
	}()
	return performHandshake(c, bufio.NewReader(c), "example.com", "/ws")
}

func TestPerformHandshakeChecksHeaders(t *testing.T) {
	if err := handshakeWith(t, "Upgrade: WebSocket\r\nConnection: keep-alive, Upgrade\r\n"); err != nil {
		t.Fatalf("корректный ответ отвергнут: %v", err)
	}
	if err := handshakeWith(t, "Connection: Upgrade\r\n"); err == nil {
		t.Fatal("ответ без Upgrade принят")
	}
	if err := handshakeWith(t, "Upgrade: websocket\r\n"); err == nil {
		t.Fatal("ответ без Connection: Upgrade принят")
	}
}
