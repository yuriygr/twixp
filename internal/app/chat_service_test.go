package app

import (
	"errors"
	"strings"
	"testing"

	"twixp/internal/domain"
)

// dropErr — отказ Twitch, как его отдаёт helix.DropError.
type dropErr struct{ code, message string }

func (e *dropErr) Error() string                      { return "сообщение не отправлено: " + e.message }
func (e *dropErr) DropReason() (code, message string) { return e.code, e.message }

// errSender — ChatSender, который всегда возвращает err.
type errSender struct{ err error }

func (s errSender) Send(domain.Channel, string, string) error { return s.err }

func connectedService(t *testing.T, sender ChatSender) *ChatService {
	t.Helper()
	tr := newFakeTransport()
	s := NewChatService(tr.newReader(), sender)
	if err := s.Connect(domain.Channel{ID: "1", Name: "chan"}); err != nil {
		t.Fatal(err)
	}
	return s
}

// DropReason отказа Twitch доходит до окна сквозь обёртку Send.
func TestSendKeepsDropReason(t *testing.T) {
	s := connectedService(t, errSender{&dropErr{code: "user_banned", message: "вы забанены"}})
	err := s.Send("привет", "")
	d, ok := err.(droppedError)
	if !ok {
		t.Fatalf("ошибка %T (%v) без DropReason", err, err)
	}
	if code, msg := d.DropReason(); code != "user_banned" || msg != "вы забанены" {
		t.Fatalf("DropReason = %q, %q", code, msg)
	}
	if !strings.Contains(err.Error(), "вы забанены") || !strings.Contains(err.Error(), "chan") {
		t.Fatalf("текст %q", err.Error())
	}
}

// Прочие ошибки DropReason не получают, а признак временности сохраняют.
func TestSendOtherErrorNoDropReason(t *testing.T) {
	s := connectedService(t, errSender{errors.New("сеть")})
	err := s.Send("привет", "")
	if err == nil {
		t.Fatal("ожидали ошибку")
	}
	if _, ok := err.(droppedError); ok {
		t.Fatal("у обычной ошибки не должно быть DropReason")
	}

	s = connectedService(t, errSender{tempError{"таймаут"}})
	if err := s.Send("привет", ""); !isTemporary(err) {
		t.Fatalf("временность потеряна: %v", err)
	}
}
