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
	// AuthRequired — Twitch больше не принимает токен: каналы сохранены,
	// но работать не будут, пока пользователь не войдёт заново.
	AuthRequired()
}

// defaultRetryDelays — паузы между повторными попытками открыть канал,
// который не открылся при восстановлении из-за временного сбоя; после
// последней паузы она повторяется.
var defaultRetryDelays = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}

// minProfileRefreshInterval — нижняя граница интервала KeepProfilesFresh:
// нулевой или отрицательный интервал превратился бы в горячий цикл
// запросов к Twitch.
const minProfileRefreshInterval = time.Minute

// ChatSupervisor — политика жизни открытых чатов: что делать, когда
// транспорт сообщает об отзыве подписки или обрыве, как восстановить чаты
// после запуска и как держать данные каналов свежими. ChatWorkspace только
// хранит открытые чаты, а решения принимает супервизор.
//
// Методы ChannelRevoked/ResubscribeFailed/Connected/Disconnected по сигнатуре
// совпадают с коллбэками транспорта (eventsub.Hub.OnRevoked и т.д.), так что
// composition root подключает их напрямую, не оборачивая в замыкания.
//
// Фоновые задачи (восстановление, повторные попытки, обновление профилей)
// останавливает Stop (Close — Stop с ожиданием).
type ChatSupervisor struct {
	workspace *ChatWorkspace
	events    SessionEvents

	// retryDelays — см. defaultRetryDelays; в тестах подменяется.
	retryDelays []time.Duration

	mu     sync.Mutex
	closed bool
	done   chan struct{}
	wg     sync.WaitGroup
}

// NewChatSupervisor создаёт супервизора над workspace. Все события уходят в
// events.
func NewChatSupervisor(workspace *ChatWorkspace, events SessionEvents) *ChatSupervisor {
	return &ChatSupervisor{
		workspace:   workspace,
		events:      events,
		retryDelays: defaultRetryDelays,
		done:        make(chan struct{}),
	}
}

// Stop останавливает фоновые задачи супервизора, не дожидаясь их: после
// него они больше не меняют workspace, ничего не сохраняют и не шлют
// событий, а задача, которая сейчас ждёт сеть (подключение, запрос
// профилей), дорабатывает этот шаг вхолостую. Поэтому при выходе сначала
// Stop, затем закрытие транспорта (оно прерывает такое ожидание) и уже
// потом Wait (см. bootstrap). Повторный вызов безопасен.
func (s *ChatSupervisor) Stop() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
}

// Wait ждёт завершения фоновых задач, но не дольше timeout (timeout <= 0 —
// без ограничения). false — не дождались. Вызывать после Stop: без него
// задачи сами не завершаются.
func (s *ChatSupervisor) Wait(timeout time.Duration) bool {
	finished := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(finished)
	}()
	if timeout <= 0 {
		<-finished
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-finished:
		return true
	case <-timer.C:
		return false
	}
}

// Close — Stop и Wait без ограничения: после возврата супервизор больше
// не трогает workspace и не шлёт событий из своих горутин. Повторный
// вызов безопасен.
func (s *ChatSupervisor) Close() {
	s.Stop()
	s.Wait(0)
}

// goBackground запускает fn в фоновой горутине, которую дождётся Close.
// false — супервизор уже закрыт, fn не запущена.
func (s *ChatSupervisor) goBackground(name string, fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer logPanic(name)
		fn()
	}()
	return true
}

// sleep ждёт d; false — супервизор закрыли раньше.
func (s *ChatSupervisor) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-s.done:
		return false
	}
}

// stopped — закрыт ли супервизор.
func (s *ChatSupervisor) stopped() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// Restore открывает чаты, сохранённые в прошлый раз. Список читается и
// передаётся workspace сразу (как удерживаемый — так добавленный
// пользователем тут же канал не затрёт сохранённые), а подключение идёт
// в фоне: вызывающий не ждёт сети. Каждый открытый канал — событие
// ChannelsChanged.
//
// Список на диске при этом не переписывается. Канал, который не открылся
// из-за временного сбоя (нет сети, таймаут, 5xx), остаётся в нём и
// открывается повторно с нарастающей паузой (см. defaultRetryDelays), пока
// не откроется или супервизор не закроют. Постоянная ошибка (канала нет,
// нет прав) убирает канал из списка и сообщается через ChannelClosed.
// Ошибка авторизации (Twitch не принимает токен) каналу не приговор: он
// остаётся и повторяется так же, а окно узнаёт об этом через AuthRequired.
func (s *ChatSupervisor) Restore(store ChannelStore) {
	saved, err := store.Load()
	if err != nil {
		log.Println("восстановить сохранённые чаты:", err)
		return
	}

	pending := s.workspace.hold(saved)
	if len(pending) == 0 {
		return
	}

	s.goBackground("восстановление чатов", func() {
		for _, ch := range pending {
			if s.stopped() {
				return
			}
			if s.tryOpenHeld(ch) {
				ch := ch
				s.goBackground("повторное открытие чата "+ch.Name, func() { s.retryHeld(ch) })
			}
		}
	})
}

// tryOpenHeld — одна попытка открыть удерживаемый канал. true — сбой
// временный, стоит попробовать ещё.
func (s *ChatSupervisor) tryOpenHeld(ch domain.Channel) (retry bool) {
	err := s.workspace.openHeld(ch.ID)
	switch {
	case err != nil && s.stopped():
		// Супервизор закрыли, пока шло подключение (выход из приложения):
		// ошибку закрывающегося транспорта нельзя считать приговором
		// каналу и вычёркивать его из сохранённого списка.
		return false
	case err == nil:
		if !s.stopped() {
			s.events.ChannelsChanged()
		}
		return false
	case err == errNotHeld || err == ErrWorkspaceClosed:
		return false // открыт или убран пользователем, либо выходим
	case isAuthRequired(err):
		// Twitch не принимает токен: канал тут ни при чём, вычёркивать его
		// нельзя. Держим как при временном сбое и сообщаем окну.
		log.Printf("восстановить чат %s (нужна повторная авторизация): %v", ch.Name, err)
		s.AuthRequired()
		return true
	case isTemporary(err):
		log.Printf("восстановить чат %s (повторим позже): %v", ch.Name, err)
		return true
	default:
		log.Printf("восстановить чат %s: %v", ch.Name, err)
		if s.workspace.dropHeld(ch.ID) {
			s.events.ChannelClosed(ch, fmt.Sprintf("не удалось открыть: %v", err))
		}
		return false
	}
}

// retryHeld повторяет открытие удерживаемого канала с нарастающей паузой.
func (s *ChatSupervisor) retryHeld(ch domain.Channel) {
	for attempt := 0; ; attempt++ {
		i := attempt
		if i >= len(s.retryDelays) {
			i = len(s.retryDelays) - 1
		}
		if !s.sleep(s.retryDelays[i]) {
			return
		}
		if !s.tryOpenHeld(ch) {
			return
		}
	}
}

// ChannelRevoked — Twitch отозвал подписку канала (status — причина, как её
// назвал Twitch). Hub убирает канал только из СВОЕГО реестра — workspace про
// это сам не узнаёт, и без этого шага канал оставался бы в сайдбаре и в
// сохранённом списке, будто ничего не случилось, хотя дальше молча не
// работал бы. Поэтому убираем его из workspace (с сохранением списка) и
// сообщаем пользователю.
func (s *ChatSupervisor) ChannelRevoked(channel domain.Channel, status string) {
	s.closeChannel(channel, fmt.Sprintf("подписка отозвана Twitch (%s)", status))
}

// ResubscribeFailed — после переподключения не удалось восстановить
// подписку канала. Временные сбои транспорт повторяет сам, сюда приходят
// только постоянные — поступаем так же, как при отзыве.
func (s *ChatSupervisor) ResubscribeFailed(channel domain.Channel, err error) {
	s.closeChannel(channel, fmt.Sprintf("не удалось восстановить подписку: %v", err))
}

// closeChannel убирает канал из workspace и сообщает причину. Если канала в
// workspace уже нет (его успели закрыть вручную), это не ошибка и в журнал
// не пишется, но сообщаем всё равно: окну это не повредит, а потерять
// событие хуже.
func (s *ChatSupervisor) closeChannel(channel domain.Channel, reason string) {
	if err := s.workspace.Remove(channel.ID); err != nil && err != ErrNotOpen {
		log.Printf("убрать канал %s после закрытия подпиской: %v", channel.Name, err)
	}
	s.events.ChannelClosed(channel, reason)
}

// AuthRequired — Twitch больше не принимает токен сессии (refresh-токен
// отозван или протух), подписки каналов создать нельзя. Каналы при этом
// не вычёркиваются: транспорт и супервизор продолжают попытки, а окно
// просит пользователя войти заново. Совпадает по сигнатуре с
// eventsub.Hub.OnAuthRequired. После Stop ничего не делает.
func (s *ChatSupervisor) AuthRequired() {
	if s.stopped() {
		return
	}
	s.events.AuthRequired()
}

// Connected — соединение с Twitch установлено.
func (s *ChatSupervisor) Connected() { s.events.ConnectionChanged(true) }

// Disconnected — соединение с Twitch оборвалось.
func (s *ChatSupervisor) Disconnected() { s.events.ConnectionChanged(false) }

// KeepProfilesFresh в фоне обновляет аватарки и имена каналов: ссылки на
// них сохраняются в момент добавления канала и сами не обновляются — без
// этого сменившаяся у стримера аватарка так и не показалась бы. Первое
// обновление идёт сразу, дальше — раз в interval (приложение может
// неделями висеть в трее); interval меньше минуты считается минутой.
// lookup запрашивает свежие данные по ID каналов (на практике —
// helix.Client.GetChannelsByIDs).
//
// Не блокирует вызывающего. Возвращает функцию остановки: она ждёт, пока
// фоновая горутина завершится (идущий запрос дорабатывает), после неё
// уведомлений и записей нет; повторный вызов безопасен. Stop супервизора
// останавливает обновление так же.
func (s *ChatSupervisor) KeepProfilesFresh(interval time.Duration, lookup func(ids []string) ([]domain.Channel, error)) (stop func()) {
	if interval < minProfileRefreshInterval {
		interval = minProfileRefreshInterval
	}

	quit := make(chan struct{})
	finished := make(chan struct{})

	started := s.goBackground("обновление профилей каналов", func() {
		defer close(finished)
		for {
			s.refreshProfilesOnce(lookup, quit)

			timer := time.NewTimer(interval)
			select {
			case <-timer.C:
			case <-quit:
				timer.Stop()
				return
			case <-s.done:
				timer.Stop()
				return
			}
		}
	})
	if !started {
		close(finished)
	}

	var once sync.Once
	return func() {
		once.Do(func() { close(quit) })
		<-finished
	}
}

// refreshProfilesOnce — один шаг KeepProfilesFresh. Паника в нём (в том
// числе в lookup) пишется в журнал и не останавливает обновление.
func (s *ChatSupervisor) refreshProfilesOnce(lookup func(ids []string) ([]domain.Channel, error), quit <-chan struct{}) {
	defer logPanic("обновление профилей каналов")

	changed, err := s.workspace.RefreshProfiles(func(ids []string) ([]domain.Channel, error) {
		fresh, err := lookup(ids)
		if s.stopped() {
			// Остановлено, пока шёл запрос: ничего не меняем и не
			// сохраняем.
			return nil, nil
		}
		return fresh, err
	})
	if err != nil {
		log.Println("обновить данные каналов:", err)
		return
	}
	if !changed {
		return
	}
	select {
	case <-quit:
		return // остановлено, пока шёл запрос: окну уже не до этого
	case <-s.done:
		return
	default:
	}
	s.events.ChannelsChanged()
}
