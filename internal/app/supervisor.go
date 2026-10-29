package app

import (
	"fmt"
	"log"
	"sync"
	"time"

	"twixp/internal/domain"
)

// SessionEvents — события жизни сессии чата, о которых должен узнать тот,
// кто показывает приложение пользователю (на практике — главное окно).
// Определены здесь, в app, а не в ui: app решает, КОГДА событие
// происходит, а как его показать — дело окна; зависеть от ui app не может.
//
// Методы могут вызываться из любых горутин: реализация сама отвечает за
// переход в UI-поток.
type SessionEvents interface {
	// ChannelClosed — чат закрылся НЕ по просьбе пользователя (Twitch
	// отозвал подписку или не удалось её восстановить после обрыва);
	// reason — причина по-человечески.
	ChannelClosed(channel domain.Channel, reason string)
	// ChannelsChanged — данные открытых каналов обновились не по действию
	// пользователя (например, сменилась аватарка), список нужно
	// перерисовать.
	ChannelsChanged()
	// ConnectionChanged — соединение с Twitch установилось (true) или
	// оборвалось (false).
	ConnectionChanged(connected bool)
}

// ChatSupervisor — политика жизни открытых чатов: что делать, когда
// транспорт сообщает об отзыве подписки или обрыве, как восстановить чаты
// после запуска и как держать данные каналов свежими. Раньше всё это жило в
// main; ChatWorkspace только хранит открытые чаты, а решения принимает
// супервизор.
//
// Методы ChannelRevoked/ResubscribeFailed/Connected/Disconnected по сигнатуре
// совпадают с коллбэками транспорта (eventsub.Hub.OnRevoked и т.д.), так что
// composition root подключает их напрямую, не оборачивая в замыкания.
type ChatSupervisor struct {
	workspace *ChatWorkspace
	events    SessionEvents
}

// NewChatSupervisor создаёт супервизора над workspace. Все события уходят в
// events.
func NewChatSupervisor(workspace *ChatWorkspace, events SessionEvents) *ChatSupervisor {
	return &ChatSupervisor{workspace: workspace, events: events}
}

// Restore открывает чаты, сохранённые в прошлый раз. Сбой одного канала (его
// уже нет, не удалось подписаться) не мешает остальным — всё идёт в журнал.
func (s *ChatSupervisor) Restore(store ChannelStore) {
	saved, err := store.Load()
	if err != nil {
		log.Println("восстановить сохранённые чаты:", err)
		return
	}

	for _, ch := range saved {
		if _, err := s.workspace.Add(ch); err != nil {
			log.Printf("восстановить чат %s: %v", ch.Name, err)
		}
	}
}

// ChannelRevoked — Twitch отозвал подписку канала (status — причина, как её
// назвал Twitch). Hub убирает канал только из СВОЕГО реестра — workspace про
// это сам не узнаёт, и без этого шага канал оставался бы в сайдбаре и в
// сохранённом списке, будто ничего не случилось, хотя дальше молча не
// работал бы. Поэтому убираем его из workspace и сообщаем пользователю.
func (s *ChatSupervisor) ChannelRevoked(channel domain.Channel, status string) {
	s.closeChannel(channel, fmt.Sprintf("подписка отозвана Twitch (%s)", status))
}

// ResubscribeFailed — после переподключения не удалось восстановить
// подписку канала; поступаем так же, как при отзыве.
func (s *ChatSupervisor) ResubscribeFailed(channel domain.Channel, err error) {
	s.closeChannel(channel, fmt.Sprintf("не удалось восстановить подписку: %v", err))
}

// closeChannel убирает канал из workspace и сообщает причину. Если канала в
// workspace уже нет (его успели закрыть вручную), всё равно сообщаем: окну
// это не повредит, а потерять событие хуже.
func (s *ChatSupervisor) closeChannel(channel domain.Channel, reason string) {
	if err := s.workspace.Remove(channel.ID); err != nil {
		log.Printf("убрать канал %s после закрытия подпиской: %v", channel.Name, err)
	}
	s.events.ChannelClosed(channel, reason)
}

// Connected — соединение с Twitch установлено.
func (s *ChatSupervisor) Connected() { s.events.ConnectionChanged(true) }

// Disconnected — соединение с Twitch оборвалось.
func (s *ChatSupervisor) Disconnected() { s.events.ConnectionChanged(false) }

// KeepProfilesFresh в фоне обновляет аватарки и имена открытых каналов:
// ссылки на них сохраняются в момент добавления канала и сами не
// обновляются — без этого сменившаяся у стримера аватарка так и не
// показалась бы. Первое обновление идёт сразу, дальше — раз в interval
// (приложение может неделями висеть в трее). lookup запрашивает свежие
// данные по ID каналов (см. TwitchAPI.GetChannelsByIDs).
//
// Не блокирует вызывающего. Возвращает функцию остановки, безопасную для
// повторного вызова.
func (s *ChatSupervisor) KeepProfilesFresh(interval time.Duration, lookup func(ids []string) ([]domain.Channel, error)) (stop func()) {
	done := make(chan struct{})

	go func() {
		for {
			changed, err := s.workspace.RefreshProfiles(lookup)
			if err != nil {
				log.Println("обновить данные каналов:", err)
			} else if changed {
				s.events.ChannelsChanged()
			}

			timer := time.NewTimer(interval)
			select {
			case <-timer.C:
			case <-done:
				timer.Stop()
				return
			}
		}
	}()

	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}
