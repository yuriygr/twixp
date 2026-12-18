//go:build windows
// +build windows

// Package ui — GUI-слой на lxn/walk для Windows XP. Зависит только от
// internal/app и internal/domain (UI → App → Domain, инфру не видит
// вовсе), собирается отдельно от остального ядра: Go 1.10.8 + GOPATH
// (GO111MODULE=off) + запиненные коммиты lxn/walk/lxn/win/
// gopkg.in/Knetic/govaluate.v3 до 24.08.2018 — см. Makefile.
//
// Окно — единственный интерфейс пользователя с приложением, поэтому
// оно обязано открыться в любом случае, даже если авторизация,
// хранилище или сеть на старте не в порядке. Все такие ошибки не
// прерывают запуск — они уходят в лог (стандартный log.Println,
// composition root настраивает его вывод в файл — GUI-подсистема
// (-H windowsgui) не имеет консоли, писать в stdout некому) и в
// нативный статус-бар внизу окна.
//
// MainWindow отвечает только за жизненный цикл окна целиком: сборку
// самого окна (единственный постоянный элемент — контейнер под
// страницы, см. pagehost.go) и путь сообщения об ошибках. Экран входа
// (page_sign.go) и экран чата (page_chat.go, sidebar.go, chatpane.go)
// — отдельные "страницы", переключаемые через pageHost; MainWindow
// только решает, какая страница должна быть показана сейчас
// (EnsureSignedIn/applySignIn), не занимаясь их внутренней логикой.
package ui

import (
	"fmt"
	"image"
	_ "image/jpeg" // декодер для аватарок Twitch — регистрируется через image.Decode
	_ "image/png"  // Twitch отдаёт и то, и другое в зависимости от аватарки
	"log"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"
	"github.com/lxn/win"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// ImageFetcher скачивает и декодирует картинку по URL — обычную
// публичную HTTPS-ссылку на CDN, токен не нужен. Используется для двух
// разных вещей, которым обеим нужно ровно одно и то же ("скачать +
// декодировать"): аватарки каналов в сайдбаре (см. AvatarURL) и иконки
// бейджей в истории чата (см. chatPane.ensureBadgeIcon).
// UI-слою не нужно знать про net/http или infra/nettls напрямую —
// composition root даёт готовую реализацию. Ресайз до нужного размера —
// уже забота конкретного потребителя (см. toSidebarIcon в sidebar.go),
// а не этой функции: это чисто вопрос того, как картинка будет
// отрисована, к загрузке отношения не имеет.
type ImageFetcher func(url string) (image.Image, error)

// SettingsSaver сохраняет настройки целиком (то же самое, что делает
// store.Store.SaveSettings) — целиком, а не по одному изменённому
// полю: settingsDialog и так уже держит актуальный domain.Settings
// целиком и передаёт его при каждом изменении любого переключателя.
type SettingsSaver func(domain.Settings) error

// Backend — всё, что окну нужно от остального приложения. Реализует его
// composition root (bootstrap.Container); окно про infra, хранилище и
// Twitch ничего не знает и видит только этот интерфейс.
//
// Один интерфейс вместо набора отдельных функций в конструкторе: новая
// потребность окна — это новый метод здесь, а не ещё один параметр
// ui.New и ещё одно поле.
type Backend interface {
	// SignIn выполняет вход целиком: авторизацию и разворачивание рабочей
	// сессии (Helix-клиент, EventSub-хаб, ChatWorkspace, восстановление
	// сохранённых чатов).
	//
	// events — куда сообщать о событиях сессии (отзыв подписки, смена
	// соединения, обновление каналов): окно передаёт себя, поэтому backend
	// не должен знать о нём заранее и "присоединять" его отдельным шагом.
	//
	// onPrompt == nil — сигнал "попробуй только тихо, без интерактива"
	// (аналог app.AuthService.TryReuse): используется автоматически при
	// старте окна, чтобы вернувшемуся пользователю не пришлось лишний раз
	// жать "Войти". onPrompt != nil — сигнал "можно и интерактивно", он же
	// и есть способ показать пользователю код устройства; используется
	// только в ответ на клик по кнопке "Войти".
	SignIn(events app.SessionEvents, onPrompt func(domain.DeviceCode)) (Session, error)

	// CancelSignIn прерывает ожидание кода в идущем интерактивном SignIn:
	// тот возвращает app.ErrAuthCanceled. Без идущего входа ничего не
	// делает.
	CancelSignIn()

	// FetchImage скачивает и декодирует картинку по ссылке (с кэшем).
	FetchImage(url string) (image.Image, error)

	// LoadSettings читает сохранённые настройки. Без error в сигнатуре —
	// "настроек ещё нет" не ошибка, а нормальный случай первого запуска
	// (см. domain.DefaultSettings).
	LoadSettings() domain.Settings
	// SaveSettings сохраняет настройки целиком, а не по одному полю:
	// диалог настроек и так держит актуальный domain.Settings целиком.
	SaveSettings(domain.Settings) error

	// StartupWarning — предупреждение о деградации, которое надо показать
	// пользователю сразу (например, "хранилище в памяти, настройки не
	// сохраняются"); пусто, если всё в порядке.
	StartupWarning() string

	// OnSecondLaunch регистрирует действие на повторный запуск exe (окну
	// нужно показать себя). f вызывается из фоновой горутины.
	OnSecondLaunch(f func())
}

// SignIn — вход, уже привязанный к окну (см. Backend.SignIn): так его
// получают страница входа и тихий вход при старте.
type SignIn func(onPrompt func(domain.DeviceCode)) (Session, error)

// statusReporter — общий канал сообщений об ошибках/статусе для
// MainWindow и его дочерних контроллеров (sidebar, chatPane). Оба
// реализованы через MainWindow, чтобы ошибка из любого места всегда
// попадала в лог и статус-бар одним и тем же путём — независимо от
// того, где именно она произошла.
type statusReporter interface {
	logAndShowError(err error)
	setStatus(text string)
}

// MainWindow — окно приложения целиком. Единственный постоянный
// элемент содержимого — контейнер под страницы (pageHost, см.
// pagehost.go): сам он никогда не скрывается и не пересоздаётся,
// меняется только то, какая страница внутри него сейчас построена
// (страница входа или страница чата). Это заодно и единственный
// надёжный способ избежать целого класса багов старой lxn/walk с
// невидимыми при создании виджетами — см. подробности в pagehost.go.
type MainWindow struct {
	window     *walk.MainWindow
	statusItem *walk.StatusBarItem
	// connectionStatusItem — статус соединения EventSub ("Подключено"/
	// "Переподключение...", см. ConnectionChanged). Пусто до первого
	// подключения (до входа Hub ещё не существует, и "Подключение..."
	// сбивало бы с толку на странице входа).
	connectionStatusItem *walk.StatusBarItem
	pages                *pageHost

	sidebar  *sidebar
	chatPane *chatPane

	backend Backend
	signIn  SignIn

	// settings — текущие настройки (см. domain.Settings). Загружаются
	// один раз в New(), до входа — часть из них (AlwaysOnTop) имеет
	// смысл применить сразу, не дожидаясь чата. settingsDialog читает и
	// мутирует этот же экземпляр через MainWindow, а не держит свою
	// копию — единственный источник истины на всё время работы
	// приложения.
	settings domain.Settings
	// saveSettings — куда сохранять settings после каждого изменения в
	// settingsDialog (см. applySettings).
	saveSettings SettingsSaver

	// wasMinimized — было ли окно в предыдущий SizeChanged свёрнутым.
	// Нужно только для onMainWindowSizeChanged/redrawClientEdges — см.
	// комментарий там.
	wasMinimized bool

	// trayIcon — значок в системном трее (см. setupTrayIcon), виден всё
	// время работы приложения независимо от того, показано окно или
	// спрятано. nil, если создать не удалось (см. setupTrayIcon) — тогда
	// закрытие крестиком просто закрывает приложение как обычно, без
	// сворачивания.
	trayIcon *walk.NotifyIcon
	// exiting — true, когда закрытие запрошено по-настоящему (пункт
	// "Закрыть" в меню трея), а не крестиком окна — onWindowClosing
	// смотрит на этот флаг, чтобы отличить "спрятать в трей" от
	// "действительно выйти", и во втором случае не перехватывать закрытие.
	exiting bool

	// done закрывается при выходе: останавливает фоновые повторы входа.
	done     chan struct{}
	shutdown bool

	// signPage — показанная сейчас страница входа (nil — показана
	// страница чата или ещё ничего). Только из UI-потока.
	signPage *signInPage
}

// authRetryDelay — пауза между повторами входа, пока Twitch недоступен, а
// токен сохранён (см. app.ErrAuthUnavailable).
const authRetryDelay = 15 * time.Second

// New строит окно (но не запускает событийный цикл — см. Run) вместе
// с постоянным контейнером под страницы — сам контейнер ни разу не
// бывает невидимым, см. MainWindow. Композиционный корень должен сразу
// после New запустить EnsureSignedIn в отдельной горутине — сама New
// это не делает специально, чтобы не гнаться за собственным ещё не
// присвоенным указателем (см. EnsureSignedIn).
func New(backend Backend) (*MainWindow, error) {
	m := &MainWindow{
		backend:      backend,
		settings:     backend.LoadSettings(),
		saveSettings: backend.SaveSettings,
		done:         make(chan struct{}),
	}
	// Окно передаёт себя как приёмник событий сессии: backend узнаёт о нём
	// только в момент входа, отдельного шага "присоединить окно" нет.
	m.signIn = func(onPrompt func(domain.DeviceCode)) (Session, error) {
		return backend.SignIn(m, onPrompt)
	}
	fetchImage := ImageFetcher(backend.FetchImage)

	// chatPane создаётся первым, чтобы sidebar мог захватить его
	// методы (ensureWatching/showChannel) как коллбэки — на момент
	// вызова newSidebar нужен уже существующий (пусть ещё без виджетов)
	// указатель на chatPane, а не наоборот. Сами виджеты обоих
	// появятся позже, при первом показе страницы чата — см.
	// applySignIn/page_chat.go.
	m.chatPane = newChatPane(m, fetchImage)
	m.sidebar = newSidebar(fetchImage, m, m.chatPane.ensureWatching, func(channel domain.Channel) {
		m.chatPane.showChannel(channel.ID)
		m.chatPane.ensureWatching(channel)
	}, m.chatPane.forget)

	if err := m.build(); err != nil {
		return nil, err
	}

	// build() — единственное место, где в итоге появляется настоящий
	// *walk.MainWindow (через AssignTo в declarative-дереве). sidebar/
	// chatPane используют его только для Synchronize из фоновых
	// горутин — это не зависит от того, построены ли уже их
	// собственные виджеты (см. выше), поэтому эту ссылку можно отдать
	// сразу, не дожидаясь входа.
	m.sidebar.window = m.window
	m.chatPane.window = m.window

	// Применяем настройки сразу — тумблеры chatView/sidebar безопасны
	// для вызова и до входа (см. их nil-проверки на widget): просто
	// запоминают значение, а настоящая перерисовка случится позже,
	// когда виджеты появятся (см. chatView.attach). AlwaysOnTop же
	// требует m.window, который к этому моменту уже есть.
	m.applySettings(m.settings)

	// Повторный запуск exe — показать это окно. Подписка до Run безопасна:
	// Synchronize дождётся цикла сообщений.
	backend.OnSecondLaunch(m.notifySecondLaunch)

	if warning := backend.StartupWarning(); warning != "" {
		m.showStartupWarning(warning)
	}

	return m, nil
}

// MainWindow принимает события сессии чата (см. app.SessionEvents).
var _ app.SessionEvents = (*MainWindow)(nil)

// Run запускает событийный цикл. Блокируется, пока пользователь не
// закроет окно.
func (m *MainWindow) Run() {
	m.window.Run()
}

func (m *MainWindow) build() error {
	icon := appIcon()

	var pageContainer *walk.Composite

	err := (declarative.MainWindow{
		AssignTo: &m.window,
		Icon:     icon,
		Title:    "TwiXP",
		// Вместо прежнего разрешения 800x480 сделал поменьше чтобы при открытии
		// окна на EEEPC окно не выезжало за пределы
		Size:    declarative.Size{Width: 760, Height: 440},
		MinSize: declarative.Size{Width: 480, Height: 320},
		Layout:  declarative.VBox{MarginsZero: true, SpacingZero: true},
		StatusBarItems: []declarative.StatusBarItem{
			// Порядок важен: части статус-бара у walk не умеют сами
			// растягиваться под окно, когда их больше одной (это работает
			// только для единственной части) — первым двум даём разумную
			// фиксированную ширину, последней — заведомо избыточную
			// (10000), чтобы визуально забрать всё оставшееся место:
			// отрисовка всё равно обрежется по реальной ширине бара,
			// реального переполнения не бывает.
			{AssignTo: &m.connectionStatusItem, Width: 160},
			{AssignTo: &m.statusItem, Text: "Запуск...", Width: 10000},
		},
		Children: []declarative.Widget{
			declarative.Composite{
				AssignTo: &pageContainer,
				Layout:   declarative.HBox{MarginsZero: true, SpacingZero: true},
			},
		},
	}).Create()
	if err != nil {
		return fmt.Errorf("создать окно: %v", err)
	}

	m.pages = newPageHost(pageContainer)

	// На сворачивание/восстановление окна — см. onMainWindowSizeChanged.
	m.window.SizeChanged().Attach(m.onMainWindowSizeChanged)

	// См. onMouseWheel — единственное место, где вообще нужно знать про
	// колесо мыши на уровне всего окна, а не конкретного виджета.
	m.window.MouseWheel().Attach(m.onMouseWheel)

	// Попап "@" стоит в экранных координатах — при перемещении окна
	// закрываем его, а не оставляем висеть на старом месте.
	m.window.BoundsChanged().Attach(func() {
		if popup := m.chatPane.mentionPopup; popup != nil && popup.ownerMoved() {
			m.chatPane.closeMentionPopup()
		}
	})

	if err := m.setupTrayIcon(icon); err != nil {
		// Не фатально — просто не будет сворачивания в трей, крестик
		// закроет приложение как обычно (onWindowClosing это учитывает).
		log.Println("трей:", err)
	}
	m.window.Closing().Attach(m.onWindowClosing)

	return nil
}

// setupTrayIcon создаёт значок в системном трее с меню "Открыть"/
// "Выход" и делает его видимым сразу — значок живёт всё время работы
// приложения, а не появляется только при сворачивании (иначе правый
// клик "а как выйти, если окно спрятано" был бы неоткуда сделать).
func (m *MainWindow) setupTrayIcon(icon *walk.Icon) error {
	ni, err := walk.NewNotifyIcon()
	if err != nil {
		return fmt.Errorf("создать значок трея: %v", err)
	}

	if icon != nil {
		if err := ni.SetIcon(icon); err != nil {
			return fmt.Errorf("иконка трея: %v", err)
		}
	}
	if err := ni.SetToolTip("TwiXP"); err != nil {
		return fmt.Errorf("подсказка трея: %v", err)
	}

	openAction := walk.NewAction()
	_ = openAction.SetText("Открыть")
	openAction.Triggered().Attach(m.restoreFromTray)
	if err := ni.ContextMenu().Actions().Add(openAction); err != nil {
		return fmt.Errorf("пункт меню трея: %v", err)
	}

	closeAction := walk.NewAction()
	_ = closeAction.SetText("Закрыть")
	closeAction.Triggered().Attach(func() {
		// exiting — сигнал onWindowClosing не прятать окно в трей, а
		// пропустить закрытие (там же и остановка UI, см. shutdownUI).
		m.exiting = true
		m.window.Close()
	})
	if err := ni.ContextMenu().Actions().Add(closeAction); err != nil {
		return fmt.Errorf("пункт меню трея: %v", err)
	}

	// Левый одиночный клик тоже разворачивает окно, а не только двойной
	// — так вели себя трей-иконки большинства мессенджеров эпохи, под
	// которую сделан весь остальной интерфейс, не заставлять же тут
	// целиться именно в двойной клик.
	ni.MouseDown().Attach(func(x, y int, button walk.MouseButton) {
		if button == walk.LeftButton {
			m.restoreFromTray()
		}
	})

	if err := ni.SetVisible(true); err != nil {
		return fmt.Errorf("показать значок трея: %v", err)
	}

	m.trayIcon = ni
	return nil
}

// onWindowClosing перехватывает закрытие крестиком: вместо выхода
// прячет окно и оставляет приложение работать в трее — EventSub
// продолжает получать сообщения в фоне, и накопленная за сессию история
// никуда не пропадает. Если выходим по-настоящему (пункт "Закрыть" в
// меню трея) или трея нет вовсе, закрытие проходит, а UI
// останавливается (shutdownUI).
func (m *MainWindow) onWindowClosing(canceled *bool, reason walk.CloseReason) {
	if m.exiting || m.trayIcon == nil {
		m.shutdownUI()
		return
	}

	*canceled = true
	m.window.SetVisible(false)

	if !m.settings.TrayHintShown && m.trayIcon != nil {
		// Запоминаем навсегда (в настройках на диске), а не на сессию —
		// подсказка показывается только при самом первом сворачивании.
		m.settings.TrayHintShown = true
		if m.saveSettings != nil {
			if err := m.saveSettings(m.settings); err != nil {
				log.Println("сохранить флаг подсказки трея:", err)
			}
		}
		_ = m.trayIcon.ShowInfo("TwiXP", `Приложение продолжает работать в трее. Чтобы закрыть его полностью, кликните правой кнопкой по значку и выберите "Выход".`)
	}
}

// shutdownUI останавливает UI перед выходом из цикла сообщений: фоновые
// повторы входа, обработку событий чата, значок трея. Сеть здесь не
// трогается — сессию, хаб и workspace закрывает composition root после
// Run. Повторный вызов ничего не делает.
func (m *MainWindow) shutdownUI() {
	if m.shutdown {
		return
	}
	m.shutdown = true
	close(m.done)

	m.chatPane.Shutdown()
	m.window.SetVisible(false)
	if m.trayIcon != nil {
		// Иначе значок "призраком" висит в трее до наведения мыши.
		m.trayIcon.Dispose()
		m.trayIcon = nil
	}
}

// restoreFromTray возвращает окно на экран: из трея (клик на "Открыть" в
// меню значка или левый клик на сам значок, см. setupTrayIcon), из
// свёрнутого состояния и из-под других окон. Вызывать только из UI-потока.
func (m *MainWindow) restoreFromTray() {
	m.window.SetVisible(true)

	hwnd := m.window.Handle()
	// SetVisible не разворачивает свёрнутое окно: оно уже "видимое", только
	// лежит кнопкой в панели задач. А безусловный SW_RESTORE нельзя: он
	// заодно свернул бы обратно в обычный размер окно, которое пользователь
	// развернул на весь экран.
	if win.GetWindowLong(hwnd, win.GWL_STYLE)&win.WS_MINIMIZE != 0 {
		win.ShowWindow(hwnd, win.SW_RESTORE)
	}
	win.SetForegroundWindow(hwnd)
}

// showStartupWarning показывает предупреждение, которое должно оставаться
// видимым всё время работы (например, "хранилище в памяти, настройки не
// сохраняются"). Выводится и в статус-баре, и в заголовке окна: статус-бар
// очищается после входа, а заголовок остаётся. Безопасен для вызова из
// любой горутины.
func (m *MainWindow) showStartupWarning(text string) {
	m.window.Synchronize(func() {
		_ = m.window.SetTitle("TwiXP — " + text)
		m.setStatus(text)
	})
}

// notifySecondLaunch сообщает, что пользователь запустил приложение ещё
// раз: второй экземпляр завершился, а первому нужно показать своё окно.
// Безопасен для вызова из любой горутины (см. singleinstance).
func (m *MainWindow) notifySecondLaunch() {
	m.window.Synchronize(m.restoreFromTray)
}

// applySettings применяет settings ко всем виджетам, которые от них
// зависят, и запоминает как текущие (m.settings) — источник истины для
// settingsDialog. Безопасен для вызова в любой момент, в том числе до
// входа (см. New()) — тумблеры chatView/sidebar сами разбираются, есть
// ли уже виджет, которому есть что перерисовывать (см. их nil-проверки
// на widget).
func (m *MainWindow) applySettings(s domain.Settings) {
	m.settings = s

	m.chatPane.view.setShowTimestamps(s.ShowTimestamps)
	m.chatPane.view.setShowBadges(s.ShowBadges)
	m.chatPane.view.setHighlightMentions(s.HighlightMentions)
	m.chatPane.view.setFontSize(s.FontSize)
	m.chatPane.setMentionAutocomplete(s.MentionAutocomplete)
	m.sidebar.setShowAvatars(s.ShowChannelAvatars)

	// Модальные окна walk снимает TOPMOST с владельца при закрытии —
	// runModal возвращает его обратно (см. dialog_common.go).
	setTopmost(m.window, s.AlwaysOnTop)
}

// onSettingsClicked открывает диалог настроек (см. settingsdialog.go) —
// кнопка "Настройки" под списком каналов (см. page_chat.go).
func (m *MainWindow) onSettingsClicked() {
	showSettingsDialog(m.window, m.settings, m.saveSettings, m.applySettings)
}

// onMainWindowSizeChanged перерисовывает утопленную 3D-окантовку
// (WS_EX_CLIENTEDGE) у виджетов, у которых она есть (LineEdit — по
// умолчанию, TableView и chatView — вручную через nativeClientEdge /
// SetWindowPos в sidebar.go/chatview.go), когда окно только что
// развернули из свёрнутого состояния.
//
// Причина та же, что уже была найдена в этом проекте для другого бага
// (см. п.6 старой истории — виджет, невидимый в момент разметки,
// навсегда остаётся нулевого размера): BoxLayout пропускает реальный
// SetWindowPos у ребёнка, если заново посчитанный размер совпадает с
// уже закэшированным. После разворачивания размер как раз возвращается
// к тому же, что был ДО сворачивания, — то есть настоящего WM_SIZE у
// LineEdit/TableView/chatView может и не случиться, а рамка, стёртая
// при сворачивании, сама себя перерисовать не может.
//
// GetClientRect у свёрнутого окна всегда возвращает 0×0 — этим и
// пользуемся, чтобы отличить "просто изменили размер" от "было
// свёрнуто, а теперь развёрнуто". SizeChanged — обычное высокоуровневое
// событие walk (см. WindowBase.SizeChanged в vendor lxn/walk), оно
// публикуется на любой WM_SIZE без различения SIZE_MINIMIZED/
// SIZE_RESTORED — сырой wParam нам и не нужен, разворачивание видно и
// так, по самому факту "было 0×0, стало не 0×0".
func (m *MainWindow) onMainWindowSizeChanged() {
	bounds := m.window.ClientBounds()
	minimized := bounds.Width == 0 && bounds.Height == 0

	if !minimized && m.wasMinimized {
		m.redrawClientEdges()
	}
	m.wasMinimized = minimized
}

// onMouseWheel: на XP WM_MOUSEWHEEL приходит окну с фокусом ввода (обычно
// поле сообщения), а не тому, что под курсором. Необработанное колесо
// DefWindowProc поднимает по цепочке родителей до MainWindow; здесь оно
// отдаётся чату, если курсор над ним.
//
// Колесо, пришедшее прямо чату (фокус на нём, прокрутка неактивных окон
// на Win7+, KatMouse), чат обрабатывает сам в своём сабклассе и дальше не
// передаёт — поэтому двойной прокрутки нет.
func (m *MainWindow) onMouseWheel(x, y int, button walk.MouseButton) {
	widget := m.chatPane.chatWidget
	if widget == nil {
		return // страница чата ещё не построена — сворачивать нечего
	}

	// x/y у WM_MOUSEWHEEL — координаты ЭКРАНА, а не клиентской области,
	// в отличие от остальных мышиных сообщений (та же причина: раз
	// сообщение в принципе может уйти в другое окно, координаты не
	// имеют смысла быть относительными к какому-то одному из них) — see
	// MSDN. Поэтому сравниваем прямо с GetWindowRect, без
	// ScreenToClient.
	var rect win.RECT
	if !win.GetWindowRect(widget.Handle(), &rect) {
		return
	}
	if x < int(rect.Left) || x >= int(rect.Right) || y < int(rect.Top) || y >= int(rect.Bottom) {
		return // курсор не над chatView — это не наше колесо
	}

	m.chatPane.view.onMouseWheel(x, y, button)
}

// redrawClientEdges — тот же самый вызов SetWindowPos с
// SWP_FRAMECHANGED, что уже используют nativeClientEdge (sidebar.go) и
// attach() у chatView (chatview.go) для ПЕРВОНАЧАЛЬНОГО появления
// рамки: без реального изменения геометрии (SWP_NOMOVE|SWP_NOSIZE)
// заставляет Windows пересчитать и перерисовать именно нерабочую
// область конкретного hwnd (WM_NCCALCSIZE/WM_NCPAINT), не трогая
// обычную клиентскую отрисовку (WM_PAINT) — та и так работает
// исправно, пропадает только рамка.
//
// Каждый виджет проверяется на nil отдельно: до входа (или пока не
// показана страница чата) часть из них ещё не создана — см.
// applySignIn/page_chat.go.
func (m *MainWindow) redrawClientEdges() {
	const swpFrameOnly = win.SWP_NOMOVE | win.SWP_NOSIZE | win.SWP_NOZORDER | win.SWP_FRAMECHANGED

	if m.chatPane.input != nil {
		win.SetWindowPos(m.chatPane.input.Handle(), 0, 0, 0, 0, 0, swpFrameOnly)
	}
	if m.sidebar.view != nil {
		win.SetWindowPos(m.sidebar.view.Handle(), 0, 0, 0, 0, 0, swpFrameOnly)
	}
	if m.chatPane.chatWidget != nil {
		win.SetWindowPos(m.chatPane.chatWidget.Handle(), 0, 0, 0, 0, 0, swpFrameOnly)
	}
}

// EnsureSignedIn пытается войти: сначала тихо по сохранённому с
// прошлого раза токену (чтобы вернувшемуся пользователю не пришлось
// лишний раз жать "Войти"), а если это не удалось — показывает
// страницу входа вместо страницы чата (см. pagehost.go). Вызывать
// ровно один раз, отдельной горутиной, и только ПОСЛЕ того как
// вызывающий код присвоил результат New() в свою переменную — сама New
// эту горутину не запускает, чтобы не читать ещё не записанный (в
// терминах видимости между горутинами) указатель на самих себя. Можно
// вызывать до Run(): m.window.Synchronize ставит колбэк в очередь
// сообщений окна и выполнит его сразу же, как только запустится цикл
// обработки.
//
// Без сессии работать нельзя — если построить ни страницу входа, ни
// страницу чата не удалось (само по себе крайне маловероятно —
// единственный реалистичный случай это баг в дереве виджетов, а не
// внешние обстоятельства), показывать пустое окно бессмысленно,
// приложение закрывается.
//
// Если Twitch недоступен, а токен сохранён (app.ErrAuthUnavailable),
// страница входа показывается в режиме ожидания, а вход повторяется в
// фоне каждые authRetryDelay, пока не получится или не придёт другая
// ошибка.
func (m *MainWindow) EnsureSignedIn() {
	for {
		result, err := m.signIn(nil)
		if err == nil {
			m.window.Synchronize(func() {
				if !m.shutdown {
					m.applySignIn(result)
				}
			})
			return
		}

		if err != app.ErrAuthUnavailable {
			log.Println("тихий вход не удался:", err)
			m.window.Synchronize(func() {
				if m.shutdown {
					return
				}
				m.setStatus("Не авторизован")
				m.showSignInPage(false)
			})
			return
		}

		log.Println("вход: нет связи с Twitch, повтор через", authRetryDelay)
		m.window.Synchronize(func() {
			if m.shutdown {
				return
			}
			m.setStatus("Нет связи с Twitch, повторяем…")
			m.showSignInPage(true)
		})

		select {
		case <-m.done:
			return
		case <-time.After(authRetryDelay):
		}
	}
}

// showSignInPage показывает страницу входа (если она ещё не показана) в
// обычном режиме или в режиме ожидания связи. Только из UI-потока.
func (m *MainWindow) showSignInPage(waiting bool) {
	if m.signPage == nil {
		page := newSignInPage(m.signIn, m.backend.CancelSignIn, m.applySignIn, m.onSignInUnavailable, m.done)
		if err := m.pages.show(page.factory()); err != nil {
			log.Println("построить страницу входа:", err)
			m.window.Close()
			return
		}
		m.signPage = page
	}
	m.signPage.setWaiting(waiting)
}

// onSignInUnavailable — интерактивный вход упёрся в недоступность Twitch
// при сохранённом токене: переходим к фоновым повторам тихого входа.
func (m *MainWindow) onSignInUnavailable() {
	m.setStatus("Нет связи с Twitch, повторяем…")
	m.showSignInPage(true)
	go m.EnsureSignedIn()
}

// applySignIn переключает на страницу чата и подключает к ней
// результат входа. Строит страницу чата заново при каждом вызове —
// на практике вызывается ровно один раз за сессию (либо сразу после
// тихого входа, либо один раз из signInPage), но это не предположение,
// на которое опирается код: pageHost.show просто идемпотентно заменяет
// текущую страницу, какая бы она ни была.
func (m *MainWindow) applySignIn(result Session) {
	signPage := m.signPage
	m.signPage = nil
	if signPage != nil {
		signPage.close()
	}
	if err := m.pages.show(buildChatPage(m)); err != nil {
		log.Println("построить страницу чата:", err)
		m.window.Close()
		return
	}
	if signPage != nil {
		// Виджеты страницы входа уже уничтожены — картинку можно освободить.
		signPage.disposeImages()
	}

	// Один объект на оба компонента: вошли — значит, есть всё сразу
	// (рабочая сессия, зритель, доступ к Twitch).
	session := &result
	m.sidebar.setSession(session)
	m.chatPane.setSession(session)

	m.setStatus("")
	m.sidebar.reload()
}

// ChannelClosed сообщает пользователю, что чат закрылся не по его
// инициативе — отзыв подписки Twitch'ом или провал пересоздания подписки
// после реконнекта (см. app.ChatSupervisor). Уведомление не модальное:
// строка в статус-баре и баллон трея (заметен и при спрятанном окне).
// Модальное окно останавливало бы чат, а при нескольких закрытых разом
// каналах выстраивалось бы в очередь. Безопасен для вызова из любой
// горутины.
func (m *MainWindow) ChannelClosed(channel domain.Channel, reason string) {
	m.window.Synchronize(func() {
		if m.shutdown {
			return
		}
		log.Printf("канал %s закрыт: %s", channel.Name, reason)
		name := channel.DisplayName
		if name == "" {
			name = channel.Name
		}
		m.setStatus(fmt.Sprintf("Чат %s закрыт: %s", name, reason))
		if m.trayIcon != nil {
			_ = m.trayIcon.ShowWarning("Чат закрыт",
				fmt.Sprintf("%s: %s\r\nОткрыть заново можно кнопкой \"Добавить канал\".", name, reason))
		}
		m.sidebar.reload()
	})
}

// ChannelsChanged сообщает, что данные открытых каналов обновились не по
// действию пользователя (например, фоновое обновление аватарок и имён
// после входа — см. app.ChatSupervisor.KeepProfilesFresh), и список слева
// нужно перерисовать. Безопасен для вызова из любой горутины, в том числе
// до завершения входа (тогда sidebar просто ничего не делает — при
// завершении входа список всё равно будет прочитан заново).
func (m *MainWindow) ChannelsChanged() {
	m.window.Synchronize(func() {
		m.sidebar.refreshChannels()
		// Без открытых чатов хаб не держит соединение и о его состоянии не
		// сообщает — иначе в статус-баре так и висело бы «Переподключение...».
		if m.sidebar.session != nil && len(m.sidebar.session.Workspace.List()) == 0 {
			_ = m.connectionStatusItem.SetText("")
		}
	})
}

// logAndShowError — стандартный путь для рядовых ошибок выполнения
// (не хватило сети на отправку, канал не нашёлся и т.п.): пишем в лог
// (composition root настраивает его вывод в файл — окно
// GUI-подсистемы консоли не имеет) и коротко показываем в статус-баре.
// Не модальный — не должен прерывать то, чем занят пользователь, ради
// одной неудавшейся операции. Часть интерфейса statusReporter — этим
// же путём идут ошибки из sidebar и chatPane.
func (m *MainWindow) logAndShowError(err error) {
	log.Println(err)
	m.setStatus(err.Error())
}

func (m *MainWindow) setStatus(text string) {
	_ = m.statusItem.SetText(text)
}

// authExpiredText — что показать, когда Twitch перестал принимать токен
// посреди сессии. Повторного входа без перезапуска нет сознательно:
// сессия чатов собирается один раз на процесс (см. bootstrap.SignIn).
const authExpiredText = "Сессия Twitch истекла — перезапустите приложение и войдите заново"

// AuthRequired сообщает, что Twitch больше не принимает токен (отозван
// или протух refresh-токен): каналы сохранены, но подписки на них не
// создаются (см. app.ChatSupervisor.AuthRequired). Безопасен для вызова
// из любой горутины.
func (m *MainWindow) AuthRequired() {
	m.window.Synchronize(func() {
		if m.shutdown {
			return
		}
		log.Println("Twitch не принимает токен: нужен повторный вход")
		m.setStatus(authExpiredText)
		_ = m.connectionStatusItem.SetText(authExpiredText)
	})
}

// ConnectionChanged обновляет статус соединения EventSub в статус-баре
// (см. app.ChatSupervisor.Connected/Disconnected; сам Hub про UI не
// знает). Вызывается из фоновых горутин, поэтому Synchronize — тот же
// приём, что и везде при обращении к виджетам не из UI-потока.
func (m *MainWindow) ConnectionChanged(connected bool) {
	m.window.Synchronize(func() {
		text := "Переподключение..."
		if connected {
			text = "Подключено"
		}
		_ = m.connectionStatusItem.SetText(text)
	})
}
