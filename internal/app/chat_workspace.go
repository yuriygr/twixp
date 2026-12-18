package app

import (
	"fmt"
	"log"
	"sync"
	"time"

	"twixp/internal/domain"
)

// ChatWorkspace держит коллекцию одновременно открытых чатов — по
// одному ChatService на канал — и то, какой из них сейчас активен.
// Это ровно то, что нужно сайдбару со списком чатов: Add на клик
// "добавить канал", SetActive на клик по элементу списка.
//
// Кроме открытых, workspace помнит "удерживаемые" каналы: сохранённые в
// прошлый раз, которые ещё не открылись (идёт восстановление или
// временный сбой, см. ChatSupervisor.Restore). Их не видно в List, но они
// остаются в сохраняемом списке на своих местах — временная ошибка сети
// при запуске не должна стирать каналы пользователя.
//
// Что сохраняется: onChanged вызывается только тогда, когда меняется
// список, который нужно пережить перезапуск, — пользователь добавил или
// убрал канал, канал закрыт окончательно, обновились данные каналов.
// Открытие удерживаемого канала и Close список не меняют и не сохраняют.
type ChatWorkspace struct {
	newReader func() ChatReader
	sender    ChatSender
	onChanged func([]domain.Channel)

	// addMu сериализует подключения (Add и открытие удерживаемых каналов)
	// друг с другом — единственные операции с блокирующим сетевым I/O вне
	// w.mu. Без этого при параллельном подключении к одному и тому же
	// каналу оба вызова успевали бы законнектиться, и один из результатов
	// закрывался бы — то есть дважды тратился бы rate-limit Twitch на один
	// и тот же канал впустую. Active/List/Get/SetActive/Remove им не
	// блокируются. Close берёт addMu, чтобы дождаться подключения, которое
	// уже идёт.
	addMu sync.Mutex

	mu       sync.Mutex
	sessions map[string]*chatSession
	// held — удерживаемые каналы (см. комментарий к типу).
	held map[string]domain.Channel
	// order — ID и открытых, и удерживаемых каналов в порядке добавления:
	// в этом порядке список рисуется и сохраняется.
	order  []string
	active string
	closed bool
	// gen — номер последнего снимка сохраняемого списка (растёт под mu).
	gen uint64
	// closing — сетевые закрытия, начатые Remove и ещё не законченные, по
	// ID канала: chan закрывается, когда закрытие закончено. Новое
	// подключение к тому же каналу ждёт его (см. waitClosing), иначе
	// старая подписка в транспорте ещё жива и новое подключение
	// склеилось бы с ней, а потом погибло бы вместе с ней.
	closing map[string]chan struct{}
	// closingWait — сколько подключение ждёт незаконченного закрытия
	// того же канала; см. defaultClosingWait, в тестах меньше.
	closingWait time.Duration

	// saveMu сериализует вызовы onChanged, savedGen — номер последнего
	// записанного снимка. Снимки берутся под mu, а пишутся уже без него и
	// из разных горутин (UI, хаб, фоновое обновление профилей), поэтому
	// без этого более старый снимок мог бы записаться позже нового.
	saveMu   sync.Mutex
	savedGen uint64

	// beforeSave — только для тестов: вызывается между снятием снимка и
	// его записью, чтобы воспроизвести гонку записей.
	beforeSave func()
}

// defaultClosingWait — потолок ожидания незаконченного закрытия канала
// перед новым подключением к нему: закрытие — это HTTP-отписка, у
// которой свой таймаут; дольше ждать не стоит, лучше подключиться и
// записать в журнал.
const defaultClosingWait = 20 * time.Second

type chatSession struct {
	channel domain.Channel
	service *ChatService
}

// NewChatWorkspace создаёт пустой workspace.
//
// newReader вызывается один раз на каждое подключение к каналу — чтобы
// создать для него свежий ChatReader. Конкретная реализация вправе
// сама решать, сколько за этим реально стоит физических соединений:
// например, eventsub.Hub.NewReader возвращает лёгкий per-channel
// объект поверх одного общего WebSocket-хаба, а не открывает новый
// сокет на каждый вызов — с точки зрения этого интерфейса неважно, как
// это устроено внутри, важно только чтобы Connect/Messages/Deletions/
// Close вели себя ровно так, как описано в ChatReader.
//
// sender — один общий на все каналы: Helix Send Chat Message не
// привязан к соединению конкретного канала.
//
// onChanged — сохранение списка каналов (см. комментарий к типу, когда
// он вызывается): снимок полного списка, включая удерживаемые каналы, в
// порядке добавления. Обычно это ChannelStore.Save (см.
// bootstrap.Container.SignIn), но ChatWorkspace сам не знает, что это.
// Вызовы последовательны (не параллельны друг другу) и идут в порядке
// изменений: снимок старше уже переданного не передаётся. Вызывается без
// внутренних блокировок workspace, но изнутри него нельзя ждать другие
// операции workspace, которые сами что-то сохраняют. Может быть nil.
// Читать сохранённый список при старте — забота ChatSupervisor.Restore.
func NewChatWorkspace(newReader func() ChatReader, sender ChatSender, onChanged func([]domain.Channel)) *ChatWorkspace {
	return &ChatWorkspace{
		newReader:   newReader,
		sender:      sender,
		onChanged:   onChanged,
		sessions:    make(map[string]*chatSession),
		held:        make(map[string]domain.Channel),
		closing:     make(map[string]chan struct{}),
		closingWait: defaultClosingWait,
	}
}

// Add подключается к каналу по действию пользователя и добавляет его в
// workspace; новый список сохраняется. Если канал уже открыт, повторное
// соединение не создаётся — возвращается существующая сессия. Если
// канал удерживается (ждёт повторного открытия), он открывается сразу,
// не дожидаясь очередной попытки, и остаётся на своём месте в списке.
//
// Ошибка подключения сохраняет признаки временного сбоя (Temporary() bool)
// и нужной повторной авторизации (AuthRequired() bool). После Close
// возвращает ErrWorkspaceClosed.
func (w *ChatWorkspace) Add(channel domain.Channel) (*ChatService, error) {
	if channel.ID == "" {
		return nil, fmt.Errorf("empty channel ID")
	}
	return w.connect(channel, true)
}

// connect — общая часть Add и открытия удерживаемого канала. persist —
// сохранять ли список после успеха: открытие удерживаемого канала при
// восстановлении список не меняет.
func (w *ChatWorkspace) connect(channel domain.Channel, persist bool) (*ChatService, error) {
	// addMu держим на всё подключение, включая блокирующий Connect ниже —
	// см. комментарий у поля. w.mu (быстрый, только для state) при этом
	// занимаем отдельно и ненадолго, а не на всё время I/O.
	deadline := time.Now().Add(w.closingWait)
	for {
		w.addMu.Lock()
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			w.addMu.Unlock()
			return nil, ErrWorkspaceClosed
		}
		if existing, ok := w.sessions[channel.ID]; ok {
			w.mu.Unlock()
			w.addMu.Unlock()
			return existing.service, nil
		}
		pending := w.closing[channel.ID]
		w.mu.Unlock()
		if pending == nil || time.Now().After(deadline) {
			// Новое закрытие этого канала до конца подключения появиться
			// не может: Remove закрывает только открытые каналы, а открыть
			// его, кроме нас, некому — addMu у нас.
			if pending != nil {
				log.Printf("канал %s: старое закрытие не закончилось за %v, подключаемся всё равно", channel.Name, w.closingWait)
			}
			break
		}
		// Ждём без addMu, чтобы не задерживать подключение других каналов.
		w.addMu.Unlock()
		waitClosed(pending, deadline)
	}
	defer w.addMu.Unlock()

	// service.Connect — блокирующий сетевой I/O (dial+handshake
	// eventsub-хаба, если это первый открытый канал, плюс HTTP-вызов
	// подписки), может занять секунды. Вне w.mu намеренно: иначе на это
	// время замирают все остальные операции над workspace, в том числе
	// фоновая чистка при отзыве подписки.
	reader := w.newReader()
	service := NewChatService(reader, w.sender)

	if err := service.Connect(channel); err != nil {
		// Читатель мог успеть что-то открыть (например, часть подписок) —
		// освобождаем его, иначе это повисло бы до выхода.
		if cerr := service.Close(); cerr != nil {
			log.Printf("закрыть неудавшееся подключение к %s: %v", channel.Name, cerr)
		}
		return nil, wrapError(err, "connect to channel %s", channel.Name)
	}

	w.mu.Lock()
	if w.closed {
		// Close случился, пока шло подключение: Close уже не увидит эту
		// сессию, закрываем её сами.
		w.mu.Unlock()
		if err := service.Close(); err != nil {
			log.Printf("закрыть чат %s после закрытия workspace: %v", channel.Name, err)
		}
		return nil, ErrWorkspaceClosed
	}
	if held, ok := w.held[channel.ID]; ok {
		// Удерживаемый канал открылся — остаётся на своём месте в order.
		// При явном Add данные от пользователя свежее сохранённых, при
		// восстановлении берём удерживаемые (их могло обновить
		// RefreshProfiles, пока шло подключение).
		delete(w.held, channel.ID)
		if !persist {
			channel = held
		}
	} else if !persist {
		// Восстановление, а канал за время подключения успели убрать
		// (Remove): открывать его обратно нельзя.
		w.mu.Unlock()
		if err := service.Close(); err != nil {
			log.Printf("закрыть убранный чат %s: %v", channel.Name, err)
		}
		return nil, errNotHeld
	} else {
		w.order = append(w.order, channel.ID)
	}
	w.sessions[channel.ID] = &chatSession{channel: channel, service: service}
	if w.active == "" {
		w.active = channel.ID
	}
	snapshot, gen := w.snapshotForSaveLocked()
	w.mu.Unlock()

	if persist {
		w.save(snapshot, gen)
	}
	return service, nil
}

// hold добавляет сохранённые каналы как удерживаемые: в сохраняемый
// список и в очередь на открытие, без подключения и без сохранения.
// Каналы, которые уже открыты или удерживаются, и каналы без ID
// пропускаются. Возвращает то, что действительно добавлено, — их и надо
// открывать (см. openHeld).
func (w *ChatWorkspace) hold(channels []domain.Channel) []domain.Channel {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	var added []domain.Channel
	for _, ch := range channels {
		if ch.ID == "" {
			continue
		}
		if _, ok := w.sessions[ch.ID]; ok {
			continue
		}
		if _, ok := w.held[ch.ID]; ok {
			continue
		}
		w.held[ch.ID] = ch
		w.order = append(w.order, ch.ID)
		added = append(added, ch)
	}
	return added
}

// errNotHeld — канал больше не удерживается: его успели открыть (Add) или
// убрать (Remove). Повторять попытку не нужно.
var errNotHeld = fmt.Errorf("канал больше не ждёт открытия")

// openHeld пытается открыть удерживаемый канал. Список не сохраняется —
// он не меняется. errNotHeld — канал уже не удерживается;
// ErrWorkspaceClosed — workspace закрыт; прочие ошибки — от подключения
// (с признаком Temporary()), канал при этом остаётся удерживаемым.
func (w *ChatWorkspace) openHeld(channelID string) error {
	w.mu.Lock()
	ch, ok := w.held[channelID]
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return ErrWorkspaceClosed
	}
	if !ok {
		return errNotHeld
	}

	_, err := w.connect(ch, false)
	return err
}

// dropHeld окончательно убирает удерживаемый канал (открыть его нельзя и
// повторять бессмысленно) и сохраняет список. false — канал уже не
// удерживается.
func (w *ChatWorkspace) dropHeld(channelID string) bool {
	w.mu.Lock()
	if _, ok := w.held[channelID]; !ok || w.closed {
		w.mu.Unlock()
		return false
	}
	delete(w.held, channelID)
	w.order = removeStringInPlace(w.order, channelID)
	snapshot, gen := w.snapshotForSaveLocked()
	w.mu.Unlock()

	w.save(snapshot, gen)
	return true
}

// Held возвращает удерживаемые каналы (сохранённые, но ещё не открытые)
// в порядке списка. List их не включает.
func (w *ChatWorkspace) Held() []domain.Channel {
	w.mu.Lock()
	defer w.mu.Unlock()

	var channels []domain.Channel
	for _, id := range w.order {
		if ch, ok := w.held[id]; ok {
			channels = append(channels, ch)
		}
	}
	return channels
}

// RefreshProfiles обновляет у каналов (открытых и удерживаемых) то, что
// могло измениться на стороне Twitch с момента добавления: аватарку,
// отображаемое имя и логин. Без этого ссылка на аватарку, сохранённая при
// добавлении канала, оставалась бы в state.json навсегда, и пользователь
// видел бы старую картинку даже после того, как стример её сменил.
//
// lookup получает ID каналов и возвращает их свежие данные (см.
// helix.Client.GetChannelsByIDs); каналы, которых в ответе нет, не
// трогаются. Сеть вызывается вне w.mu — так же, как в Add, чтобы не
// замораживать остальные операции над workspace на время запроса.
//
// Возвращает true, если что-то реально изменилось (тогда список уже
// сохранён, а UI стоит перечитать список каналов).
func (w *ChatWorkspace) RefreshProfiles(lookup func(ids []string) ([]domain.Channel, error)) (bool, error) {
	w.mu.Lock()
	ids := make([]string, len(w.order))
	copy(ids, w.order)
	w.mu.Unlock()
	if len(ids) == 0 {
		return false, nil
	}

	fresh, err := lookup(ids)
	if err != nil {
		return false, err
	}

	w.mu.Lock()
	changed := false
	for _, f := range fresh {
		if session, ok := w.sessions[f.ID]; ok {
			if updated := mergeProfile(session.channel, f); updated != session.channel {
				session.channel = updated
				changed = true
			}
			continue
		}
		if held, ok := w.held[f.ID]; ok {
			if updated := mergeProfile(held, f); updated != held {
				w.held[f.ID] = updated
				changed = true
			}
		}
		// Иначе канал успели закрыть, пока шёл запрос.
	}
	if !changed || w.closed {
		w.mu.Unlock()
		return changed, nil
	}
	snapshot, gen := w.snapshotForSaveLocked()
	w.mu.Unlock()

	w.save(snapshot, gen)
	return true, nil
}

// mergeProfile переносит в канал непустые свежие поля профиля.
func mergeProfile(ch, fresh domain.Channel) domain.Channel {
	if fresh.Name != "" {
		ch.Name = fresh.Name
	}
	if fresh.DisplayName != "" {
		ch.DisplayName = fresh.DisplayName
	}
	if fresh.AvatarURL != "" {
		ch.AvatarURL = fresh.AvatarURL
	}
	return ch
}

// Remove убирает канал (открытый или удерживаемый) из workspace по
// действию пользователя либо при окончательном закрытии подписки и
// сохраняет новый список. Если удалённый канал был активным, активным не
// остаётся никто — какой канал сделать активным дальше, решает
// вызывающий код (например, UI выбирает соседний элемент в сайдбаре).
//
// Канал пропадает из workspace сразу, а сетевое закрытие
// (service.Close(), которое для eventsub идёт вплоть до HTTP-отписки)
// выполняется в отдельной горутине: Remove зовут из UI-потока, и окно не
// должно ждать ответа Twitch. Ошибка закрытия только пишется в журнал —
// заново подписаться, если что, всегда можно через Add. Add того же
// канала дожидается конца этого закрытия (не дольше defaultClosingWait):
// иначе новая подписка столкнулась бы со старой, ещё не удалённой.
//
// Канала нет — ErrNotOpen.
func (w *ChatWorkspace) Remove(channelID string) error {
	w.mu.Lock()

	session, open := w.sessions[channelID]
	_, held := w.held[channelID]
	if !open && !held {
		w.mu.Unlock()
		return ErrNotOpen
	}

	delete(w.sessions, channelID)
	delete(w.held, channelID)
	w.order = removeStringInPlace(w.order, channelID)

	if w.active == channelID {
		w.active = ""
	}

	snapshot, gen := w.snapshotForSaveLocked()
	w.mu.Unlock()

	w.save(snapshot, gen)

	if open {
		w.closeInBackground(session)
	}
	return nil
}

// closeInBackground закрывает сессию убранного канала в фоне и
// регистрирует закрытие в w.closing, чтобы новое подключение к тому же
// каналу его дождалось (см. connect).
func (w *ChatWorkspace) closeInBackground(session *chatSession) {
	id := session.channel.ID
	done := make(chan struct{})

	w.mu.Lock()
	// Предыдущее закрытие того же канала могло не закончиться (подключение
	// не дождалось его, см. connect): новое считается законченным только
	// после обоих.
	prev := w.closing[id]
	w.closing[id] = done
	w.mu.Unlock()

	go func() {
		defer func() {
			if prev != nil {
				<-prev
			}
			w.mu.Lock()
			if w.closing[id] == done {
				delete(w.closing, id)
			}
			w.mu.Unlock()
			close(done)
		}()
		defer logPanic("закрытие чата " + id)
		if err := session.service.Close(); err != nil {
			log.Printf("закрыть канал %s: %v", session.channel.Name, err)
		}
	}()
}

// waitClosed ждёт закрытия ch, но не дольше deadline.
func waitClosed(ch <-chan struct{}, deadline time.Time) {
	d := time.Until(deadline)
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	}
}

// SetActive помечает канал как активный для отображения. Канала нет среди
// открытых — ErrNotOpen.
func (w *ChatWorkspace) SetActive(channelID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if _, ok := w.sessions[channelID]; !ok {
		return ErrNotOpen
	}

	w.active = channelID
	return nil
}

// Active возвращает активный канал и его ChatService. ok=false, если
// сейчас ничего не активно (например, все чаты закрыты).
func (w *ChatWorkspace) Active() (channel domain.Channel, service *ChatService, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	session, exists := w.sessions[w.active]
	if !exists {
		return domain.Channel{}, nil, false
	}
	return session.channel, session.service, true
}

// Get возвращает открытый канал и его ChatService по ID, независимо от
// того, активен ли он сейчас. В отличие от Active(), нужен, когда
// вызывающему коду интересны ВСЕ открытые каналы, а не только тот,
// что сейчас отображается — например, чтобы держать по одному
// постоянному читателю сообщений на каждый открытый чат (см.
// internal/ui), а не только на активный.
func (w *ChatWorkspace) Get(channelID string) (channel domain.Channel, service *ChatService, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	session, exists := w.sessions[channelID]
	if !exists {
		return domain.Channel{}, nil, false
	}
	return session.channel, session.service, true
}

// Channels — открытые и удерживаемые каналы (каждые в порядке списка)
// одним снимком: в отличие от пары вызовов List и Held, канал, открывшийся
// между ними, не пропадёт ни из одного списка и не попадёт в оба.
func (w *ChatWorkspace) Channels() (open, held []domain.Channel) {
	w.mu.Lock()
	defer w.mu.Unlock()

	open = make([]domain.Channel, 0, len(w.sessions))
	for _, id := range w.order {
		if s, ok := w.sessions[id]; ok {
			open = append(open, s.channel)
		} else if ch, ok := w.held[id]; ok {
			held = append(held, ch)
		}
	}
	return open, held
}

// List возвращает открытые каналы в порядке добавления — именно в
// этом порядке их рисует сайдбар. Удерживаемые каналы (см. Held) сюда не
// входят: у них нет ChatService.
func (w *ChatWorkspace) List() []domain.Channel {
	w.mu.Lock()
	defer w.mu.Unlock()

	channels := make([]domain.Channel, 0, len(w.sessions))
	for _, id := range w.order {
		if s, ok := w.sessions[id]; ok {
			channels = append(channels, s.channel)
		}
	}
	return channels
}

// Close закрывает все открытые чаты. Предназначен для завершения работы
// приложения; повторный вызов ничего не делает.
//
// Персистентный список НЕ трогает и НЕ сохраняет — это осознанно: Close
// вызывается при выходе из приложения, а не как "забыть все каналы", и
// пользователь ожидает увидеть тот же список при следующем запуске.
//
// После Close новые чаты не открываются (Add возвращает
// ErrWorkspaceClosed), а подключение, которое уже шло, Close дожидается
// и закрывает сам. Сетевое закрытие сессий идёт вне w.mu. При выходе
// сначала закрывают транспорт (eventsub.Hub.Close — после него закрытие
// читателей в сеть уже не ходит), потом workspace.
//
// Фоновые закрытия убранных раньше каналов (см. Remove) Close не ждёт:
// новых подключений после него не будет, так что мешать им нечему, а
// идущая HTTP-отписка только задержала бы выход — подписки Twitch и так
// удалит вместе с закрытым транспортом соединением.
func (w *ChatWorkspace) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()

	// Дожидаемся подключения, которое уже идёт: оно увидит closed и
	// закроет свою сессию само.
	w.addMu.Lock()
	w.addMu.Unlock()

	w.mu.Lock()
	sessions := w.sessions
	order := w.order
	w.sessions = make(map[string]*chatSession)
	w.held = make(map[string]domain.Channel)
	w.order = nil
	w.active = ""
	w.mu.Unlock()

	var firstErr error
	for _, id := range order {
		session, ok := sessions[id]
		if !ok {
			continue
		}
		if err := session.service.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("close channel %s: %v", id, err)
		}
	}
	return firstErr
}

// removeStringInPlace убирает первое совпадение target из items,
// мутируя исходный слайс (классический in-place filter из Go idioms —
// НЕ чистая функция, несмотря на то, что возвращает результат: старый
// backing array переиспользуется). Безопасно ровно потому, что
// вызывающие — только методы ChatWorkspace под w.mu, единственного
// владельца w.order, и наружу w.order не отдаётся.
func removeStringInPlace(items []string, target string) []string {
	out := items[:0]
	for _, item := range items {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

// snapshotForSaveLocked — сохраняемый список (открытые и удерживаемые
// каналы в порядке order) и его номер. Вызывать только под w.mu.
func (w *ChatWorkspace) snapshotForSaveLocked() ([]domain.Channel, uint64) {
	channels := make([]domain.Channel, 0, len(w.order))
	for _, id := range w.order {
		if s, ok := w.sessions[id]; ok {
			channels = append(channels, s.channel)
		} else if ch, ok := w.held[id]; ok {
			channels = append(channels, ch)
		}
	}
	w.gen++
	return channels, w.gen
}

// save передаёт снимок в onChanged, если более новый ещё не передан.
// Вызывать БЕЗ w.mu: вызывающая сторона (обычно — запись на диск) не
// должна иметь возможность дёрнуть что-то из ChatWorkspace изнутри
// колбэка и словить deadlock на том же w.mu.
func (w *ChatWorkspace) save(channels []domain.Channel, gen uint64) {
	if w.beforeSave != nil {
		w.beforeSave()
	}

	w.saveMu.Lock()
	defer w.saveMu.Unlock()

	if gen <= w.savedGen {
		return // уже записан более новый снимок
	}
	w.savedGen = gen
	if w.onChanged != nil {
		w.onChanged(channels)
	}
}
