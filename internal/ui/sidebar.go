//go:build windows
// +build windows

package ui

import (
	"fmt"
	"image"
	"log"
	"strings"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// avatarSize — сторона иконки в сайдбаре: размер ImageList, который walk
// создаёт для TableView (SM_CXSMICON — 16 при обычном DPI, больше при
// крупном). Картинка готовится ровно под него, без растяжения.
var avatarSize = smallIconSize()

func smallIconSize() int {
	if n := int(win.GetSystemMetrics(win.SM_CXSMICON)); n > 0 {
		return n
	}
	return 16
}

// sidebar — список открытых чатов слева: TableView с аватарками и
// поле добавления нового канала по логину. Сознательно не знает
// ничего про историю сообщений или подписки на них — об этом заботится
// chatPane, извещаемый через onChannelOpened/onChannelActivated.
type sidebar struct {
	view          *walk.TableView
	model         *channelListModel
	addChannelBtn *walk.PushButton

	window      *walk.MainWindow // для Synchronize из горутин; выставляется в New() после build()
	fetchAvatar ImageFetcher
	status      statusReporter

	// onChannelOpened вызывается для КАЖДОГО канала при reload — сигнал
	// "убедись, что канал слушается в фоне", даже если пользователь
	// сейчас смотрит на другой чат.
	onChannelOpened func(domain.Channel)
	// onChannelActivated вызывается, когда пользователь выбрал канал в
	// списке (кликом или программно сразу после добавления) — сигнал
	// "покажи историю этого канала".
	onChannelActivated func(domain.Channel)
	// onChannelRemoved вызывается сразу после того, как канал удалён
	// из workspace через контекстное меню — сигнал "забудь про него"
	// для chatPane (история, отображаемый сейчас текст).
	onChannelRemoved func(channelID string)

	// session — рабочая сессия, доступ к Twitch и вошедший пользователь
	// (см. Session). nil, пока не выполнен успешный вход, — единственный
	// признак "вход ещё не выполнен".
	session *Session

	// channelOrder — та же последовательность каналов, что сейчас
	// выставлена в model. TableView адресует элементы по индексу, а не
	// по ID, поэтому по индексу из CurrentIndexChanged нужно самим
	// найти, какому domain.Channel он соответствует.
	channelOrder []domain.Channel
	// held — каналы из channelOrder, которые сохранены, но ещё не
	// открыты (восстанавливаются в фоне, см. app.ChatWorkspace.Held). В
	// списке они с пометкой "подключение…", выбрать их нельзя, удалить —
	// можно.
	held map[string]bool
	// activeID — канал, выбранный пользователем (или автоматически);
	// по нему восстанавливается выделение после перестройки списка.
	activeID string

	// avatarsInFlight — какие каналы (по ID) уже в процессе загрузки
	// аватарки прямо сейчас. Без этого повторный reload (пока первая
	// загрузка ещё не завершилась) запустил бы вторую параллельную
	// загрузку той же самой картинки. См. pendingSet/fetchOnce в
	// asyncfetch.go — общий приём, тот же и для бейджей в chatpane.go.
	avatarsInFlight pendingSet
}

// setShowAvatars переключает показ аватарок в списке каналов (см.
// domain.Settings.ShowChannelAvatars) — просто передаточное звено к
// модели, сама логика в channelListModel.setShowAvatars.
func (s *sidebar) setShowAvatars(show bool) {
	s.model.setShowAvatars(show)
}

func newSidebar(fetchAvatar ImageFetcher, status statusReporter, onChannelOpened, onChannelActivated func(domain.Channel), onChannelRemoved func(channelID string)) *sidebar {
	return &sidebar{
		model:              newChannelListModel(),
		fetchAvatar:        fetchAvatar,
		status:             status,
		onChannelOpened:    onChannelOpened,
		onChannelActivated: onChannelActivated,
		onChannelRemoved:   onChannelRemoved,
		avatarsInFlight:    make(pendingSet),
	}
}

// setSession подключает sidebar к сессии сразу после успешного входа.
// До этого момента sidebar существует (виджеты уже построены), но пуст.
func (s *sidebar) setSession(session *Session) {
	s.session = session
}

// reload перечитывает список открытых чатов из workspace и
// перестраивает и модель, и channelOrder. Вызывать после любого
// изменения состава каналов (добавление, закрытие — не важно, по
// инициативе пользователя через контекстное меню или извне, см.
// MainWindow.ChannelClosed).
//
// Сам вычисляет, какие каналы из предыдущего s.channelOrder пропали, и
// зовёт onChannelRemoved для каждого — единственное место, которое это
// делает. Раньше это было обязанностью каждого вызывающего кода
// отдельно (onDeleteChannelClicked звал onChannelRemoved явно, ДО
// reload) — и путь закрытия канала извне (ChannelClosed) про
// это просто не знал, так что chatPane.forget для него никогда не
// вызывался: история/бейджи/chatters оставались в памяти, хотя канал
// пользователю показывался как закрытый. Теперь оба пути ведут себя
// одинаково, потому что это одна и та же функция, а не два похожих
// куска кода в разных местах.
//
// Сохранённые каналы открываются в фоне уже после входа и приходят через
// ChannelsChanged: пока канал не открыт, он показан с пометкой
// "подключение…"; когда открывается первый, он сразу выбирается (см.
// restoreSelection).
func (s *sidebar) reload() {
	if s.session == nil {
		return // вход ещё не выполнен — показывать нечего
	}
	channels, held := s.listChannels()

	live := make(map[string]bool, len(channels))
	for _, ch := range channels {
		live[ch.ID] = true
	}
	for _, ch := range s.channelOrder {
		if !live[ch.ID] {
			if ch.ID == s.activeID {
				s.activeID = ""
			}
			s.onChannelRemoved(ch.ID)
		}
	}

	s.channelOrder = channels
	s.held = held
	s.model.setChannels(channels, held)

	for _, ch := range channels {
		s.ensureAvatar(ch)
		if !held[ch.ID] {
			s.onChannelOpened(ch)
		}
	}

	s.restoreSelection()
}

// listChannels — открытые каналы, затем сохранённые, но ещё не открытые.
// Одним снимком workspace: канал, открывшийся между двумя отдельными
// запросами, иначе выпал бы из списка до следующей перерисовки.
func (s *sidebar) listChannels() ([]domain.Channel, map[string]bool) {
	channels, heldChannels := s.session.Workspace.Channels()
	held := make(map[string]bool)
	for _, ch := range heldChannels {
		held[ch.ID] = true
		channels = append(channels, ch)
	}
	return channels, held
}

// restoreSelection возвращает выделение на выбранный канал после
// перестройки списка (PublishRowsReset его сбрасывает), а если выбранного
// нет — выбирает активный в workspace или первый открытый.
func (s *sidebar) restoreSelection() {
	if s.view == nil {
		return
	}
	target := s.activeID
	if target == "" || s.held[target] {
		target = ""
		if active, _, ok := s.session.Workspace.Active(); ok {
			target = active.ID
		}
	}
	if target == "" {
		for _, ch := range s.channelOrder {
			if !s.held[ch.ID] {
				target = ch.ID
				break
			}
		}
	}
	if target != "" {
		s.selectChannel(target)
	}
}

// ensureAvatar запускает загрузку аватарки канала, если у модели ещё
// нет аватарки именно по этой ссылке и она прямо сейчас не грузится.
// Сравнение по ССЫЛКЕ, а не просто "есть ли какая-то аватарка":
// стример мог сменить аватарку, и refreshChannels принесёт новый
// AvatarURL — тогда нужно загрузить новую, а не считать вопрос
// закрытым. Пока грузится новая, старая остаётся на экране.
//
// Сеть — в отдельной горутине (fetchAvatar — блокирующий HTTP-запрос
// либо чтение дискового кэша), применение к модели — через
// Synchronize (см. fetchOnce в asyncfetch.go).
func (s *sidebar) ensureAvatar(channel domain.Channel) {
	if channel.AvatarURL == "" || s.fetchAvatar == nil || s.model.avatarURL(channel.ID) == channel.AvatarURL {
		return
	}

	url := channel.AvatarURL

	// Такая картинка уже есть (канал открывали раньше) — сеть не нужна.
	if s.model.useCachedAvatar(channel.ID, url) {
		return
	}

	// Ключ pending включает ссылку: загрузка старой ссылки не должна
	// мешать запуску загрузки новой.
	fetchOnce(s.window, s.avatarsInFlight, channel.ID+"|"+url,
		fmt.Sprintf("аватар канала %s:", channel.Name),
		func() (apply func(), err error) {
			img, err := s.fetchAvatar(url)
			if err != nil {
				return nil, err
			}

			// toSidebarIcon — это в итоге walk.NewBitmapFromImage, GDI-
			// вызов: оставляем его внутри apply (UI-поток, вызывается
			// уже после Synchronize в fetchOnce), а не здесь, в
			// фоновой горутине.
			return func() {
				// Пока грузилось, канал могли закрыть или его ссылка
				// сменилась ещё раз — не затираем актуальное старым.
				if s.currentAvatarURL(channel.ID) != url {
					return
				}
				icon, err := toSidebarIcon(img)
				if err != nil {
					log.Printf("аватар канала %s: %v", channel.Name, err)
					return
				}
				s.model.setAvatar(channel.ID, url, icon)
			}, nil
		})
}

// currentAvatarURL — актуальная ссылка на аватарку канала по ID из
// текущего списка (пустая строка, если канала в списке уже нет).
func (s *sidebar) currentAvatarURL(channelID string) string {
	for _, ch := range s.channelOrder {
		if ch.ID == channelID {
			return ch.AvatarURL
		}
	}
	return ""
}

// refreshChannels применяет обновлённые данные каналов (аватарка,
// имя — см. app.ChatWorkspace.RefreshProfiles), не трогая состав
// списка. Если состав или порядок не изменился — обновляем модель на
// месте, БЕЗ полного сброса строк (setChannels → PublishRowsReset
// мог бы сбросить выделение, которое пользователь успел сделать), и
// запускаем догрузку аватарок с новыми ссылками. Если состав всё же
// поменялся (канал закрыли параллельно) — обычный reload.
func (s *sidebar) refreshChannels() {
	if s.session == nil {
		return
	}

	channels, held := s.listChannels()
	if !sameChannelIDs(channels, s.channelOrder) || !sameSet(held, s.held) {
		s.reload()
		return
	}

	s.channelOrder = channels
	s.model.updateChannels(channels)

	for _, ch := range channels {
		s.ensureAvatar(ch)
	}
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func sameChannelIDs(a, b []domain.Channel) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

// selectChannel выделяет канал в списке по ID и делает его активным.
// Не полагаемся только на то, что SetCurrentIndex сам опубликует
// CurrentIndexChanged (см. onSidebarSelectionChanged) — если новый
// индекс совпадёт со старым (например, после удаления канала на его
// место в списке встаёт другой), событие не придёт вообще, и канал
// останется невыбранным в workspace, хотя визуально подсвечен. Прямой
// вызов activate() ниже безопасен и в паре с последующим событием
// (если оно всё-таки придёт) — SetActive/showChannel идемпотентны.
func (s *sidebar) selectChannel(channelID string) {
	for i, ch := range s.channelOrder {
		if ch.ID == channelID {
			_ = s.view.SetCurrentIndex(i)
			s.activate(ch)
			return
		}
	}
}

// activate — общий хвост для трёх путей выбора канала: клика
// пользователя (onSidebarSelectionChanged), программного выбора после
// добавления или удаления (selectChannel). Помечает канал активным в
// workspace и просит chatPane показать его историю.
//
// Канал, который ещё подключается, не активируется: чата у него пока нет.
func (s *sidebar) activate(channel domain.Channel) {
	if s.held[channel.ID] {
		return
	}
	if err := s.session.Workspace.SetActive(channel.ID); err != nil {
		if err != app.ErrNotOpen {
			s.status.logAndShowError(err)
		}
		return
	}
	s.activeID = channel.ID
	s.onChannelActivated(channel)
}

func (s *sidebar) onSidebarSelectionChanged() {
	idx := s.view.CurrentIndex()
	if idx < 0 || idx >= len(s.channelOrder) {
		return
	}
	s.activate(s.channelOrder[idx])
}

// onSidebarMouseDown выделяет строку под курсором ПЕРЕД показом
// контекстного меню. walk сам этого не делает (WM_CONTEXTMENU в
// lxn/walk — общий, безо всякой привязки к листвью: см. WM_CONTEXTMENU
// в window.go) — правый клик на невыделенной строке иначе оставил бы
// CurrentIndex указывать на то, что было выделено раньше, и пункты
// меню сработали бы не на том канале. LVM_HITTEST — низкоуровневый
// win32-вызов напрямую в TableView, потому что публичного метода
// "какая строка под точкой x,y" в этой версии walk нет (тот же приём,
// что и GetScrollInfo в chatpane.go, — не в первый раз лезем в win32
// напрямую там, где walk чего-то не даёт).
func (s *sidebar) onSidebarMouseDown(x, y int, button walk.MouseButton) {
	if button != walk.RightButton {
		return
	}

	hti := win.LVHITTESTINFO{Pt: win.POINT{X: int32(x), Y: int32(y)}}
	win.SendMessage(s.view.Handle(), win.LVM_HITTEST, 0, uintptr(unsafe.Pointer(&hti)))

	if hti.Flags == win.LVHT_NOWHERE || int(hti.IItem) < 0 {
		return
	}

	_ = s.view.SetCurrentIndex(int(hti.IItem))
}

// onChannelInfoClicked — пункт контекстного меню "Информация о канале":
// окно с аватаркой, статусом трансляции, статусом подписки и описанием
// (см. dialog_channel.go). Данные грузятся самим окном в фоне; нужные для
// этого берутся из сессии (см. Session.Twitch).
func (s *sidebar) onChannelInfoClicked() {
	channel, ok := s.currentChannel()
	if !ok || s.session == nil {
		return
	}

	showChannelDialog(s.window, channelDialogData{
		channel:    channel,
		viewerID:   s.session.Viewer.ID,
		twitch:     s.session.Twitch,
		fetchImage: s.fetchAvatar,
	})
}

// onDeleteChannelClicked — пункт контекстного меню "Удалить чат".
// Подтверждение — обычным окном walk (не MsgBox: тот останавливает
// обработку Synchronize, и чат замирал бы, пока вопрос открыт), чтобы
// случайный правый клик + Enter не закрыл чат молча.
func (s *sidebar) onDeleteChannelClicked() {
	channel, ok := s.currentChannel()
	if !ok {
		return
	}

	name := channel.DisplayName
	if name == "" {
		name = channel.Name
	}
	if !confirmDialog(s.window, "Удалить чат", fmt.Sprintf("Закрыть чат %s?", name), "Закрыть чат") {
		return
	}
	if s.session == nil {
		return
	}

	// Remove возвращается сразу (отписка идёт в фоне) и работает и для
	// ещё не открытых каналов. ErrNotOpen — канал уже закрылся сам, пока
	// был открыт вопрос.
	if err := s.session.Workspace.Remove(channel.ID); err != nil && err != app.ErrNotOpen {
		s.status.logAndShowError(fmt.Errorf("удалить чат %s: %v", channel.Name, err))
	}

	// onChannelRemoved вызовет сам reload(), сравнив workspace.List() с
	// channelOrder: если Remove не удался и канал остался, его история не
	// пропадёт. Следующий открытый канал выберет restoreSelection.
	s.reload()
}

// nativeClientEdge убирает чёрную WS_BORDER рамку у TableView и
// добавляет вместо неё нативную "утопленную" 3D-окантовку
// (WS_EX_CLIENTEDGE) — ту же самую, что по умолчанию имеют
// LineEdit/TreeView/TextEdit в этой версии walk (см. vendor lxn/walk,
// lineedit.go/treeview.go/textedit.go — везде WS_EX_CLIENTEDGE
// проставлен явно при создании), но TableView не проставляет никогда.
// Без какой-либо рамки белый список на сером фоне composite (серый —
// COLOR_BTNFACE, дефолтный фон класса у walk, см. window.go) выглядит
// как случайно потерянное оформление, а не как осознанный элемент —
// WS_EX_CLIENTEDGE это тот самый стандартный способ Windows обозначить
// "белый контентный колодец на сером chrome" (проводник, блокнот,
// список контактов — everywhere).
//
// lxn/walk жёстко прибивает WS_BORDER к внешнему hwnd самого TableView
// при создании (см. NewTableViewWithCfg в vendor lxn/walk, tableview.go)
// — ни declarative.TableView, ни сам walk.TableView не дают свойства,
// чтобы это поменять. Тот же приём, что и LVM_HITTEST в
// onSidebarMouseDown: лезем в win32 напрямую там, где walk ничего не
// предлагает.
//
// SWP_FRAMECHANGED обязателен для обеих правок: одного SetWindowLong
// недостаточно — Windows не перечитывает стиль/расш.стиль окна и не
// перерисовывает рамку, пока это явно не попросить (см. документацию
// SetWindowPos на MSDN, раздел про SWP_FRAMECHANGED).
//
// Внутренние SysListView32 (hwndFrozenLV/hwndNormalLV), которыми
// TableView рисует сами строки, WS_BORDER не получают — только их общий
// внешний контейнер, который и возвращает view.Handle(). Правки одного
// этого hwnd достаточно.
func nativeClientEdge(view *walk.TableView) {
	hwnd := view.Handle()

	style := win.GetWindowLong(hwnd, win.GWL_STYLE)
	style &^= win.WS_BORDER
	win.SetWindowLong(hwnd, win.GWL_STYLE, style)

	exStyle := win.GetWindowLong(hwnd, win.GWL_EXSTYLE)
	exStyle |= win.WS_EX_CLIENTEDGE
	win.SetWindowLong(hwnd, win.GWL_EXSTYLE, exStyle)

	win.SetWindowPos(hwnd, 0, 0, 0, 0, 0,
		win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_FRAMECHANGED)
}

// currentChannel — канал под текущим выделением сайдбара, если оно
// есть. Общий хвост для пунктов контекстного меню.
func (s *sidebar) currentChannel() (domain.Channel, bool) {
	idx := s.view.CurrentIndex()
	if idx < 0 || idx >= len(s.channelOrder) {
		return domain.Channel{}, false
	}
	return s.channelOrder[idx], true
}

// onAddChannelClicked открывает модальный диалог добавления канала
// (см. dialog_add_channel.go) и, если пользователь выбрал каналы или ввёл
// логин и нажал "Добавить", резолвит их и открывает. Резолв логина и Add
// — блокирующий сетевой I/O, поэтому уходит в отдельную горутину:
// дёргать его прямо в обработчике клика значило бы заморозить окно на
// время сетевого запроса.
func (s *sidebar) onAddChannelClicked() {
	if s.session == nil {
		return
	}

	// Уже открытые каналы диалогу нужны, чтобы не предлагать их в списке
	// подписок ещё раз.
	open := make(map[string]bool, len(s.channelOrder))
	for _, ch := range s.channelOrder {
		open[ch.ID] = true
	}

	logins, ok := showAddChannelDialog(s.window, addChannelDialogData{
		twitch:   s.session.Twitch,
		viewerID: s.session.Viewer.ID,
		open:     open,
	})
	if !ok {
		return
	}

	if s.window == nil {
		return
	}
	s.addChannelBtn.SetEnabled(false)
	go s.addChannels(logins)
}

// addChannels — тело onAddChannelClicked, в отдельной горутине (см. её
// комментарий). Добавляет каналы по очереди: сбой на одном (нет такого
// канала, не удалось подписаться) не мешает остальным, а все ошибки
// собираются в одно сообщение в статус-баре.
//
// s.session выставляется в setSession после входа, а кнопка "Добавить
// канал" физически существует только на странице чата, которая строится
// уже после успешного входа (см. applySignIn) — то есть сейчас нажать её
// раньше, чем сессия выставлена, невозможно. Проверка ниже — не на случай,
// что это когда-нибудь станет неверным незаметно: без неё nil-сессия
// обернулась бы совсем не показательной паникой где-то в глубине
// горутины, а не понятной ошибкой в статус-баре.
//
// Кнопка "Добавить канал" включается обратно в любом исходе, в том числе
// при панике в сетевом коде.
func (s *sidebar) addChannels(logins []string) {
	var (
		lastAdded domain.Channel
		added     bool
		failures  []string
	)

	defer func() {
		if r := recover(); r != nil {
			log.Println("добавить канал: паника:", r)
			s.window.Synchronize(func() { s.addChannelBtn.SetEnabled(true) })
		}
	}()

	session := s.session // читаем один раз: дальше работаем в горутине

	for _, login := range logins {
		if session == nil {
			failures = append(failures, fmt.Sprintf("%s: sidebar ещё не подключён к рабочей сессии", login))
			continue
		}

		channel, err := session.Twitch.GetChannelByLogin(login)
		if err == nil {
			_, err = session.Workspace.Add(channel)
		}
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", login, err))
			continue
		}

		lastAdded, added = channel, true
	}

	s.window.Synchronize(func() {
		s.addChannelBtn.SetEnabled(true)

		if len(failures) > 0 {
			s.status.logAndShowError(fmt.Errorf("не добавлено — %s", strings.Join(failures, "; ")))
		}

		if added {
			s.reload()
			s.selectChannel(lastAdded.ID)
		}
	})
}

// channelListModel — модель для TableView сайдбара: список каналов с
// аватарками. walk.TableModelBase даёт события (RowsReset и т.п.),
// RowCount/Value/Image — наши. walk сам определяет через приведение
// типов, что модель реализует ImageProvider — отдельно регистрировать
// это нигде не нужно.
type channelListModel struct {
	walk.TableModelBase

	channels []domain.Channel

	// bitmaps — картинки аватарок по ссылке. Живут всё время работы
	// приложения и НИКОГДА не освобождаются, а канал только ссылается на
	// нужную через avatarURLs. Причин две, обе из внутренностей lxn/walk:
	//
	//  1. TableView кэширует индекс картинки в своём ImageList по АДРЕСУ
	//     Go-объекта *walk.Bitmap, не удерживая сам объект. Освободи мы
	//     объект после удаления канала, сборщик мусора мог бы отдать тот же
	//     адрес новой картинке, и новый канал показал бы чужую аватарку.
	//  2. У Bitmap нет финализатора: объект, ставший мусором без Dispose,
	//     оставляет утёкший GDI-хэндл (а их у процесса на XP ограниченное
	//     число).
	//
	// Память под это ограничена числом разных аватарок за сеанс (картинка
	// 16×16, около килобайта): повторное добавление канала или возврат
	// прежней аватарки не создают новых объектов.
	bitmaps map[string]*walk.Bitmap
	// avatarURLs — какую ссылку (ключ bitmaps) показывает канал, по
	// Channel.ID. Отсутствие записи = аватарка ещё не загружена. Заодно
	// позволяет заметить смену аватарки: если AvatarURL канала стал
	// другим, картинку надо загрузить заново.
	avatarURLs map[string]string

	// showAvatars — переключатель из настроек (см. domain.Settings).
	// true по умолчанию (newChannelListModel) — так модель ведёт себя
	// ровно как раньше, пока applySettings не подъехал с настоящим
	// значением после входа.
	showAvatars bool

	// held — каналы, которые ещё подключаются (подпись "подключение…").
	held map[string]bool
}

func newChannelListModel() *channelListModel {
	return &channelListModel{
		bitmaps:     make(map[string]*walk.Bitmap),
		avatarURLs:  make(map[string]string),
		showAvatars: true,
	}
}

func (m *channelListModel) RowCount() int {
	return len(m.channels)
}

func (m *channelListModel) Value(row, _ int) interface{} {
	ch := m.channels[row]
	name := ch.DisplayName
	if name == "" {
		name = ch.Name
	}
	if m.held[ch.ID] {
		return name + " (подключение…)"
	}
	return name
}

// Image — часть интерфейса walk.ImageProvider. nil означает "иконки
// пока нет" — walk просто оставляет место под неё пустым, а не ломает
// вёрстку строки. Тем же nil пользуемся и для "аватарки выключены в
// настройках" — не нужно отдельно менять TableView, достаточно того,
// что уже умеет ImageProvider.
func (m *channelListModel) Image(row int) interface{} {
	if !m.showAvatars {
		return nil
	}
	if bmp, ok := m.bitmaps[m.avatarURLs[m.channels[row].ID]]; ok {
		return bmp
	}
	return nil
}

// setShowAvatars переключает показ аватарок и просит TableView
// перечитать все строки — сами скачанные картинки при этом никуда не
// деваются (avatars не трогаем), просто Image() либо отдаёт их, либо
// нет.
func (m *channelListModel) setShowAvatars(show bool) {
	if m.showAvatars == show {
		return
	}
	m.showAvatars = show
	m.PublishRowsReset()
}

// setChannels заменяет список каналов целиком (см. sidebar.reload) —
// зовётся при каждом добавлении/удалении канала, а не только на входе.
//
// avatars чистим здесь же: ключ там — channelID, а сам кэш раньше не
// подчищался НИКОГДА, ни при удалении канала, ни тут — на каждое
// открыть-закрыть-открыть-другой копился ещё один *walk.Bitmap
// (HBITMAP, GDI-объект с жёстким лимитом на процесс). Дешевле всего
// чистить сразу тут, а не заводить отдельный forget-путь только под
// это: набор каналов и так пересобирается целиком на каждое изменение.
func (m *channelListModel) setChannels(channels []domain.Channel, held map[string]bool) {
	m.channels = channels
	m.held = held

	live := make(map[string]bool, len(channels))
	for _, ch := range channels {
		live[ch.ID] = true
	}
	// Картинки (bitmaps) не трогаем — см. комментарий у поля; убираем только
	// привязку закрытого канала к ним.
	for id := range m.avatarURLs {
		if !live[id] {
			delete(m.avatarURLs, id)
		}
	}

	m.PublishRowsReset()
}

// updateChannels подменяет данные каналов на месте — тот же набор и
// порядок, что уже в модели (это вызывающий код проверяет сам, см.
// sidebar.refreshChannels), — и просит перерисовать строки без
// PublishRowsReset, чтобы не сбросить выделение.
func (m *channelListModel) updateChannels(channels []domain.Channel) {
	m.channels = channels
	for row := range channels {
		m.PublishRowChanged(row)
	}
}

// avatarURL — ссылка, по которой загружена текущая аватарка канала
// (пустая строка, если аватарка ещё не загружена).
func (m *channelListModel) avatarURL(channelID string) string {
	return m.avatarURLs[channelID]
}

// setAvatar привязывает к каналу только что загруженную картинку по
// ссылке url. Если такая ссылка уже есть в bitmaps (параллельная загрузка
// успела раньше), берём существующий объект, а новый, который TableView
// ещё не видел, освобождаем сразу — безопасно именно поэтому.
func (m *channelListModel) setAvatar(channelID, url string, bmp *walk.Bitmap) {
	if _, ok := m.bitmaps[url]; ok {
		bmp.Dispose()
	} else {
		m.bitmaps[url] = bmp
	}
	m.avatarURLs[channelID] = url
	m.publishRowOf(channelID)
}

// useCachedAvatar привязывает к каналу уже загруженную по этой ссылке
// картинку, если она есть (например, канал закрыли и открыли снова), без
// сети и без нового GDI-объекта. false — такой картинки ещё нет.
func (m *channelListModel) useCachedAvatar(channelID, url string) bool {
	if _, ok := m.bitmaps[url]; !ok {
		return false
	}
	m.avatarURLs[channelID] = url
	m.publishRowOf(channelID)
	return true
}

// publishRowOf просит перерисовать строку канала.
func (m *channelListModel) publishRowOf(channelID string) {
	for row, ch := range m.channels {
		if ch.ID == channelID {
			m.PublishRowChanged(row)
			return
		}
	}
}

// toSidebarIcon уменьшает картинку до avatarSize×avatarSize и
// заворачивает в walk.Bitmap. Ресайз — свой, нарочно простой
// (nearest-neighbor): для иконки 16×16 качество некритично, а тащить
// внешнюю зависимость (golang.org/x/image, ещё один коммит для
// пиновки под Go 1.10.8) ради этого не стоит.
func toSidebarIcon(img image.Image) (*walk.Bitmap, error) {
	resized := domain.ResizeNearest(img, avatarSize)
	return walk.NewBitmapFromImage(resized)
}
