package app

import (
	"fmt"
	"strings"
	"sync"

	"twixp/internal/domain"
)

// ChatService оркестрирует чтение и отправку сообщений для одного
// канала. Он не знает ничего про WebSocket, HTTP или формат ответов
// Twitch — вся эта работа делегирована ChatReader/ChatSender,
// которые ему передали при создании.
type ChatService struct {
	reader ChatReader
	sender ChatSender

	// mu защищает channel/connected/connecting. Сам сетевой вызов
	// reader.Connect идёт вне mu: иначе Send из UI-потока ждал бы, пока
	// идёт подключение (секунды, а без сети — до таймаута).
	mu         sync.Mutex
	channel    domain.Channel
	connected  bool
	connecting bool
}

// NewChatService связывает ChatService с конкретной парой reader/sender.
func NewChatService(reader ChatReader, sender ChatSender) *ChatService {
	return &ChatService{reader: reader, sender: sender}
}

// Connect открывает соединение чата для указанного канала и только
// затем его сохраняет.
//
// Не идемпотентен НАМЕРЕННО — повторный вызов (в том числе с другим
// каналом или параллельный первому) возвращает ошибку, а не тихо
// переподключается или молча открывает второе соединение поверх
// первого: ChatWorkspace создаёт ровно один ChatService на канал и
// вызывает Connect ровно один раз, так что повторный вызов — всегда
// признак ошибки в вызывающем коде.
//
// Ошибка reader.Connect оборачивается с сохранением признака временного
// сбоя (Temporary() bool, см. isTemporary): по нему ChatWorkspace и
// ChatSupervisor решают, повторять ли попытку.
func (s *ChatService) Connect(channel domain.Channel) error {
	s.mu.Lock()
	if s.connected || s.connecting {
		name := s.channel.Name
		s.mu.Unlock()
		return fmt.Errorf("chat service is already connected to channel %s", name)
	}
	s.connecting = true
	s.channel = channel
	s.mu.Unlock()

	err := s.reader.Connect(channel)

	s.mu.Lock()
	s.connecting = false
	if err == nil {
		s.connected = true
	} else {
		s.channel = domain.Channel{}
	}
	s.mu.Unlock()

	if err != nil {
		return wrapError(err, "connect chat reader")
	}
	return nil
}

// Messages отдаёт поток входящих сообщений чата.
func (s *ChatService) Messages() <-chan domain.ChatMessage {
	return s.reader.Messages()
}

// Deletions отдаёт поток удалений сообщений (см. ChatReader.Deletions).
func (s *ChatService) Deletions() <-chan domain.MessageDeletion {
	return s.reader.Deletions()
}

// ChatModes отдаёт поток режимов чата (см. ChatReader.ChatModes).
func (s *ChatService) ChatModes() <-chan domain.ChatModes {
	return s.reader.ChatModes()
}

// Send отправляет сообщение в текущий подключённый канал.
// replyToMessageID — ID сообщения, на которое отвечаем, либо "" для
// обычного сообщения (не Twitch-реплая). Ошибка отправителя сохраняет
// Temporary/AuthRequired/DropReason (см. wrapError).
func (s *ChatService) Send(text string, replyToMessageID string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("message text must not be empty")
	}

	s.mu.Lock()
	channel := s.channel
	connected := s.connected
	s.mu.Unlock()

	if !connected || channel.ID == "" {
		return fmt.Errorf("chat service is not connected")
	}

	if err := s.sender.Send(channel, text, replyToMessageID); err != nil {
		// wrapError, а не fmt.Errorf: окну нужен DropReason() отказа Twitch.
		return wrapError(err, "send chat message to channel %s", channel.Name)
	}
	return nil
}

// Close освобождает соединение чата.
func (s *ChatService) Close() error {
	return s.reader.Close()
}
