//go:build windows
// +build windows

// Страница входа. Показывается вместо страницы чата (см. pagehost.go),
// когда тихий вход по сохранённому токену не удался — см.
// MainWindow.EnsureSignedIn. Это обычная страница, а не модальный
// диалог: на Eee PC (800×480) окно может открыться частично за краем
// экрана, и модальный диалог на всё время входа не дал бы его
// перетащить.
//
// Оформление — как у обычного диалога XP: системный шрифт (walk по
// умолчанию — MS Shell Dlg 2 8 pt, на XP это Tahoma 8), отступ от краёв
// 11 px, между контролами 7 px, кнопки 75×23 справа внизу (размер кнопки
// walk сам считает как 50×14 DLU). Содержимое — колонка естественной
// ширины, прижатая к левому верхнему углу, и не растягивается на больших
// окнах.
//
// У страницы два вида: стартовый (текст, статус, кнопки) и панель с
// кодом (группа «Вход с телефона…»: QR слева, шаги справа). Виды не
// прячутся, а строятся заново во вложенном pageHost — по той же причине,
// что и страницы окна: виджет, скрытый при первой раскладке, в этой
// версии walk остаётся нулевого размера.
//
// Браузера на машине может не быть, поэтому главный путь — телефон: QR
// с адресом подтверждения или короткий адрес и код для ручного ввода.
// Адрес — ссылка SysLink (signin_controls.go), код — поле только для
// чтения: выделяется и копируется Ctrl+C.
//
// Однострочные Label вместо многострочных: walk.Label создаётся с
// SS_CENTERIMAGE, а с ним STATIC не переносит строки. Поэтому длинные
// шаги разбиты на короткие строки вручную, под ширину 800×480.
package ui

import (
	"fmt"
	"log"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"
	"github.com/lxn/win"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/qr"
)

// signInState — что сейчас показывает страница входа.
type signInState int

const (
	signInIdle       signInState = iota // кнопка «Войти»
	signInRequesting                    // ждём код от Twitch
	signInWaiting                       // нет связи с Twitch, повторы идут в MainWindow
	signInCode                          // показан код
	signInExpired                       // код истёк, кнопка «Новый код»
)

// countdownInterval — как часто обновлять «Код действует ещё N мин.».
const countdownInterval = 15 * time.Second

// Метрики диалога XP в пикселях при 96 DPI (масштабируются dpiScale).
const (
	dlgMargin     = 11  // от краёв страницы (7 DLU)
	dlgSpacing    = 7   // между связанными контролами
	dlgButtonGap  = 6   // между кнопками (4 DLU)
	groupPadX     = 9   // поля внутри группы слева и справа
	groupPadTop   = 4   // под подписью группы (её высоту walk уже отступил)
	groupPadBot   = 9   // внизу группы
	groupColGap   = 11  // между QR и шагами
	stepGap       = 6   // между шагами
	stepCodeGap   = 3   // между «2. Введите код:» и полем
	startMinWidth = 300 // ширина колонки стартового вида
)

// Размер QR-кода: сторона не больше qrMaxSide пикселей (qrSmallSide, если
// страница ниже qrChrome+qrMaxSide; qrChrome — всё, кроме QR, при 96
// DPI), масштаб целый и не меньше qrMinScale — иначе модули сливаются и
// камера код не прочтёт. Пиксели QR не масштабируются по DPI: камере
// важен размер модуля на экране, а не шрифт.
const (
	qrMaxSide   = 165
	qrSmallSide = 125
	qrChrome    = 130
	qrMinScale  = 2
)

const signInIntro = "Чтобы пользоваться чатом, войдите в Twitch."

// signInPage — контроллер страницы входа. Не знает про MainWindow: ему
// нужны функции входа и его отмены и коллбэки, вызываемые в UI-потоке —
// onSuccess после успешного входа и onUnavailable, когда Twitch
// недоступен, а токен сохранён (app.ErrAuthUnavailable).
type signInPage struct {
	root  *walk.Composite
	form  walk.Form
	views *pageHost

	signIn        SignIn
	cancelSignIn  func()
	onSuccess     func(Session)
	onUnavailable func()
	done          <-chan struct{} // закрывается при выходе из приложения

	state  signInState
	closed bool // страница больше не показывается
	busy   bool // идёт вызов signIn
	// attempt — номер попытки входа: ответы прежних попыток игнорируются.
	attempt int
	// canceled — текущую попытку отменили («Отмена» или истёк код).
	canceled bool

	code     domain.DeviceCode
	qr       *walk.Bitmap // QR текущего кода; nil — не построен
	codeFont win.HFONT    // шрифт поля с кодом; 0 — не создан

	signInBtn *walk.PushButton // «Войти» / «Новый код»
	codeEdit  *codeBox
	countdown *walk.Label // nil, если срок кода неизвестен
	note      *walk.Label
	cancelBtn *walk.PushButton
	stopTick  chan struct{}
}

func newSignInPage(signIn SignIn, cancelSignIn func(), onSuccess func(Session), onUnavailable func(), done <-chan struct{}) *signInPage {
	return &signInPage{
		signIn:        signIn,
		cancelSignIn:  cancelSignIn,
		onSuccess:     onSuccess,
		onUnavailable: onUnavailable,
		done:          done,
	}
}

// factory — pageFactory для pageHost.show (см. pagehost.go).
func (p *signInPage) factory() pageFactory {
	return func(parent walk.Container) (*walk.Composite, error) {
		if err := p.build(parent); err != nil {
			return nil, err
		}
		return p.root, nil
	}
}

func (p *signInPage) build(parent walk.Container) error {
	var first *walk.Composite
	err := (declarative.Composite{
		AssignTo: &p.root,
		Layout:   declarative.VBox{MarginsZero: true, SpacingZero: true},
		Children: []declarative.Widget{p.startView(&first, signInIdle)},
	}).Create(declarative.NewBuilder(parent))
	if err != nil {
		return err
	}
	p.form = p.root.Form()
	p.views = &pageHost{container: p.root, current: first}
	p.state = signInIdle
	p.markDefault()
	p.focusDefault()
	return nil
}

// post выполняет f в UI-потоке, если страница к тому времени ещё
// показывается. Через окно, а не через p.root: Synchronize шлёт
// сообщение в HWND виджета, а root к этому моменту может быть уничтожен.
func (p *signInPage) post(f func()) {
	p.form.Synchronize(func() {
		if !p.closed {
			f()
		}
	})
}

// close отмечает страницу закрытой (её сменила страница чата) и
// останавливает обратный отсчёт.
func (p *signInPage) close() {
	p.closed = true
	p.stopCountdown()
}

// disposeGDI освобождает QR и шрифт кода. Вызывать, когда виджеты
// страницы уже уничтожены: ImageView не кэширует картинку по адресу, но
// рисует её до своего уничтожения; поле с кодом — тем же шрифтом.
func (p *signInPage) disposeGDI() {
	p.disposeQR()
	if p.codeFont != 0 {
		win.DeleteObject(win.HGDIOBJ(p.codeFont))
		p.codeFont = 0
	}
}

// disposeQR освобождает QR прежнего кода (шрифт остаётся для следующего).
func (p *signInPage) disposeQR() {
	if p.qr != nil {
		p.qr.Dispose()
		p.qr = nil
	}
}

// setWaiting переключает режим ожидания связи с Twitch (фоновые повторы
// входа идут в MainWindow.EnsureSignedIn).
func (p *signInPage) setWaiting(waiting bool) {
	if p.busy {
		return
	}
	target := signInIdle
	if waiting {
		target = signInWaiting
	}
	if p.state != target {
		p.showStart(target)
	}
}

// show заменяет вид страницы. attach (может быть nil) достраивает вид
// контролами, которые создаются не декларативно. Ошибка построения
// (баг в дереве виджетов) оставляет прежний вид.
func (p *signInPage) show(state signInState, view func(**walk.Composite) declarative.Widget, attach func() error) bool {
	err := p.views.show(func(parent walk.Container) (*walk.Composite, error) {
		var c *walk.Composite
		if err := view(&c).Create(declarative.NewBuilder(parent)); err != nil {
			return nil, err
		}
		if attach != nil {
			if err := attach(); err != nil {
				c.SetVisible(false)
				c.SetParent(nil)
				c.Dispose()
				return nil, err
			}
		}
		return c, nil
	})
	if err != nil {
		log.Println("страница входа:", err)
		return false
	}
	p.state = state
	p.markDefault()
	p.focusDefault()
	return true
}

// focusDefault ставит фокус на главный контрол вида: поле с кодом
// (выделенным — сразу Ctrl+C) или кнопку по умолчанию.
func (p *signInPage) focusDefault() {
	switch {
	case p.state == signInCode && p.codeEdit != nil:
		p.codeEdit.focusAll()
	case p.signInBtn != nil && p.signInBtn.Enabled():
		p.signInBtn.SetFocus()
	}
}

// showStart показывает стартовый вид и освобождает QR и шрифт прежнего
// кода.
func (p *signInPage) showStart(state signInState) {
	p.stopCountdown()
	p.countdown, p.note, p.cancelBtn, p.codeEdit = nil, nil, nil, nil
	p.show(state, func(c **walk.Composite) declarative.Widget { return p.startView(c, state) }, nil)
	if p.state != signInCode {
		p.disposeGDI()
	}
}

// dialogColumn — содержимое вида как у диалога XP: колонка
// естественной ширины (не меньше minWidth) с отступом dlgMargin от краёв,
// прижатая к левому верхнему углу. Распорки забирают лишнее место: без
// них BoxLayout раздал бы его поровну между строками.
func dialogColumn(assign **walk.Composite, minWidth int, rows ...declarative.Widget) declarative.Widget {
	m := dpiScale(dlgMargin)
	return declarative.Composite{
		AssignTo: assign,
		Layout: declarative.VBox{
			Margins:     declarative.Margins{Left: m, Top: m, Right: m, Bottom: m},
			SpacingZero: true,
		},
		Children: []declarative.Widget{
			declarative.Composite{
				Layout: declarative.HBox{MarginsZero: true, SpacingZero: true},
				Children: []declarative.Widget{
					declarative.Composite{
						MinSize:  declarative.Size{Width: minWidth},
						Layout:   declarative.VBox{MarginsZero: true, Spacing: dpiScale(dlgSpacing)},
						Children: rows,
					},
					declarative.HSpacer{},
				},
			},
			declarative.VSpacer{},
		},
	}
}

// buttonBar — нижняя строка: статус слева (status nil — без него),
// кнопки справа.
func buttonBar(status declarative.Widget, buttons ...declarative.Widget) declarative.Widget {
	var children []declarative.Widget
	if status != nil {
		children = append(children, status)
	}
	children = append(children, declarative.HSpacer{})
	children = append(children, buttons...)
	return declarative.Composite{
		Layout:   declarative.HBox{MarginsZero: true, Spacing: dpiScale(dlgButtonGap)},
		Children: children,
	}
}

// markDefault рисует главную кнопку вида как кнопку по умолчанию
// (жирная рамка). MainWindow — не диалог, и walk сам BS_DEFPUSHBUTTON не
// ставит (PushButton.WndProc делает это только для dialogish).
func (p *signInPage) markDefault() {
	if p.state != signInCode && p.signInBtn != nil {
		p.signInBtn.SendMessage(win.BM_SETSTYLE, win.BS_DEFPUSHBUTTON, 1)
	}
}

func (p *signInPage) startView(assign **walk.Composite, state signInState) declarative.Widget {
	status := ""
	switch state {
	case signInRequesting:
		status = "Запрашиваем код у Twitch…"
	case signInWaiting:
		status = "Нет связи с Twitch, повторяем…"
	case signInExpired:
		status = "Срок действия кода истёк."
	}
	var statusLabel declarative.Widget
	if status != "" {
		statusLabel = declarative.Label{Text: status}
	}

	var buttons []declarative.Widget
	if state == signInExpired {
		buttons = append(buttons,
			declarative.PushButton{AssignTo: &p.signInBtn, Text: "Новый код", OnClicked: p.onSignInClicked},
			declarative.PushButton{Text: "Отмена", OnClicked: p.onExpiredCancel},
		)
	} else {
		enabled := state == signInIdle
		buttons = append(buttons, declarative.PushButton{
			AssignTo:  &p.signInBtn,
			Text:      "Войти",
			Enabled:   enabled,
			OnClicked: p.onSignInClicked,
		})
	}

	return dialogColumn(assign, dpiScale(startMinWidth),
		declarative.Label{Text: signInIntro},
		buttonBar(statusLabel, buttons...),
	)
}

// codeView — панель с кодом; второй результат достраивает ссылку и поле
// с кодом (их нет в declarative в нужном виде, см. signin_controls.go).
func (p *signInPage) codeView() (func(**walk.Composite) declarative.Widget, func() error) {
	// Отступ продолжения шага — ширина "1. " тем же шрифтом, что у
	// Label/SysLink, чтобы текст встал ровно под текстом первой строки.
	font := p.root.Font()
	m := newTextMeasurer()
	indent := m.measure("1. ", font, 0, textFlagsSingle).Width
	lineH := m.lineHeight(font)
	m.dispose()
	if indent <= 0 {
		indent = dpiScale(12) // HSpacer{Size: 0} стал бы жадной распоркой
	}
	if lineH <= 0 {
		lineH = dpiScale(13)
	}

	short := linkMarkup.Replace(p.code.ShortVerificationURI())
	plain := "1. Откройте " + short
	markup := "1. Откройте <a>" + short + "</a>"

	var linkRow, codeRow *walk.Composite
	indented := func(w declarative.Widget) declarative.Widget {
		return declarative.Composite{
			Layout:   declarative.HBox{MarginsZero: true, SpacingZero: true},
			Children: []declarative.Widget{declarative.HSpacer{Size: indent}, w},
		}
	}

	steps := []declarative.Widget{
		declarative.Composite{AssignTo: &linkRow, Layout: declarative.VBox{MarginsZero: true, SpacingZero: true}},
	}
	if p.qr != nil {
		steps = append(steps, indented(declarative.Label{Text: "или наведите камеру телефона на код."}))
	}
	steps = append(steps,
		declarative.VSpacer{Size: dpiScale(stepGap)},
		declarative.Label{Text: "2. Введите код:"},
		declarative.VSpacer{Size: dpiScale(stepCodeGap)},
		declarative.Composite{
			AssignTo: &codeRow,
			Layout:   declarative.HBox{MarginsZero: true, SpacingZero: true},
			Children: []declarative.Widget{declarative.HSpacer{Size: indent}},
		},
		declarative.VSpacer{Size: dpiScale(stepGap)},
		declarative.Label{Text: "3. Подтвердите вход — окно продолжит само."},
		declarative.VSpacer{},
	)

	var panel []declarative.Widget
	if p.qr != nil {
		s := p.qr.Size()
		size := declarative.Size{Width: s.Width, Height: s.Height}
		panel = append(panel, declarative.Composite{
			Layout: declarative.VBox{MarginsZero: true, SpacingZero: true},
			Children: []declarative.Widget{
				declarative.ImageView{
					Image:   p.qr,
					Mode:    declarative.ImageViewModeCenter,
					MinSize: size,
					MaxSize: size,
				},
				declarative.VSpacer{},
			},
		})
	}
	panel = append(panel, declarative.Composite{
		Layout:   declarative.VBox{MarginsZero: true, SpacingZero: true},
		Children: steps,
	})

	var status declarative.Widget
	if left := p.code.MinutesLeft(time.Now()); left >= 0 {
		status = declarative.Label{AssignTo: &p.countdown, Text: countdownText(left)}
	}

	view := func(assign **walk.Composite) declarative.Widget {
		return dialogColumn(assign, 0,
			declarative.Label{Text: signInIntro},
			declarative.GroupBox{
				Title: "Вход с телефона или другого компьютера",
				Layout: declarative.HBox{
					Margins: declarative.Margins{
						Left:   dpiScale(groupPadX),
						Top:    dpiScale(groupPadTop),
						Right:  dpiScale(groupPadX),
						Bottom: dpiScale(groupPadBot),
					},
					Spacing: dpiScale(groupColGap),
				},
				Children: panel,
			},
			// Пустой Label walk меряет как {0, 0} и после SetText не
			// пересчитывает (calculateTextSize, window.go) — поэтому
			// высота строки задана заранее.
			declarative.Label{AssignTo: &p.note, MinSize: declarative.Size{Height: lineH}},
			buttonBar(status, declarative.PushButton{
				AssignTo:  &p.cancelBtn,
				Text:      "Отмена",
				OnClicked: p.onCancelClicked,
			}),
		)
	}

	attach := func() error {
		if p.codeFont == 0 {
			p.codeFont = newCodeFont()
		}
		box, err := newCodeBox(codeRow, p.code.UserCode, p.codeFont)
		if err != nil {
			return err
		}
		if _, err := walk.NewHSpacer(codeRow); err != nil {
			return err
		}
		p.codeEdit = box

		if _, err := newNativeLink(linkRow, markup, plain, p.onOpenClicked); err != nil {
			// Нет comctl32 v6 — адрес текстом и кнопка рядом.
			log.Println("ссылка SysLink недоступна, вместо неё кнопка:", err)
			return (declarative.Composite{
				Layout: declarative.HBox{MarginsZero: true, Spacing: dpiScale(dlgButtonGap)},
				Children: []declarative.Widget{
					declarative.Label{Text: labelText(plain)},
					declarative.PushButton{Text: "Открыть…", OnClicked: p.onOpenClicked},
					declarative.HSpacer{},
				},
			}).Create(declarative.NewBuilder(linkRow))
		}
		return nil
	}
	return view, attach
}

// countdownText — строка срока действия кода; left — целые минуты
// (domain.DeviceCode.MinutesLeft).
func countdownText(left int) string {
	if left <= 0 {
		return "Срок действия кода истёк."
	}
	return fmt.Sprintf("Код действует ещё %d мин.", left)
}

// setLabel меняет текст. SetText сам не гарантирует перерисовку:
// updateParentLayout в Label.SetText (vendor lxn/walk, label.go)
// пропускает перепозиционирование при неизменных Bounds.
func setLabel(l *walk.Label, text string) {
	if l == nil {
		return
	}
	l.SetText(text)
	l.Invalidate()
}

func (p *signInPage) onSignInClicked() {
	if p.busy {
		return
	}
	log.Println("вход: нажата кнопка входа")
	p.busy = true
	p.canceled = false
	p.attempt++
	attempt := p.attempt
	p.signInBtn.SetEnabled(false)
	// Вид меняется через очередь: кнопка, чей обработчик сейчас
	// выполняется, при смене вида уничтожается.
	p.post(func() {
		if p.attempt == attempt && p.state != signInCode {
			p.showStart(signInRequesting)
		}
	})
	go p.interactiveSignIn(attempt)
}

func (p *signInPage) interactiveSignIn(attempt int) {
	// -H windowsgui — без консоли: паника в горутине без recover молча
	// убила бы процесс. Лучше потерять попытку, записать в журнал и дать
	// нажать «Войти» ещё раз.
	defer func() {
		if r := recover(); r != nil {
			log.Println("вход: паника:", r)
			p.post(func() { p.finish(attempt, Session{}, fmt.Errorf("%v", r)) })
		}
	}()

	log.Println("вход: запрашиваю device code")
	result, err := p.signIn(func(code domain.DeviceCode) {
		log.Println("вход: получен device code, показываю пользователю")
		p.post(func() {
			if p.attempt == attempt {
				p.showCode(code)
			}
		})
	})

	log.Println("вход: signIn вернулся, err =", err)
	p.form.Synchronize(func() {
		if p.closed {
			// Страницу уже сменила страница чата (или приложение
			// закрывается): показывать нечего.
			return
		}
		p.finish(attempt, result, err)
	})
}

// finish обрабатывает конец попытки входа в UI-потоке.
func (p *signInPage) finish(attempt int, result Session, err error) {
	if attempt != p.attempt {
		return
	}
	p.busy = false
	p.stopCountdown()
	select {
	case <-p.done:
		return // приложение закрывается
	default:
	}

	expired := p.state == signInCode && p.code.MinutesLeft(time.Now()) == 0
	switch {
	case err == nil:
		p.onSuccess(result)
	case err == app.ErrAuthUnavailable:
		if p.onUnavailable != nil {
			p.onUnavailable()
		}
	case expired:
		p.showStart(signInExpired)
	case p.canceled || err == app.ErrAuthCanceled:
		p.showStart(signInIdle)
	default:
		p.showStart(signInIdle)
		messageDialog(p.form, "Не удалось войти", err.Error())
	}
}

// showCode строит QR (один раз на код) и показывает панель с кодом.
func (p *signInPage) showCode(code domain.DeviceCode) {
	p.code = code
	p.disposeQR()
	p.qr = p.buildQR(code.VerificationURI)
	p.signInBtn = nil // кнопка стартового вида уничтожится вместе с ним
	view, attach := p.codeView()
	if !p.show(signInCode, view, attach) {
		return
	}
	p.startCountdown()
}

// buildQR рисует адрес подтверждения QR-кодом (уровень M) в bitmap с
// целым масштабом под доступную высоту. nil — не получилось (адрес
// слишком длинный, нет GDI-ресурсов): страница обойдётся без QR.
func (p *signInPage) buildQR(uri string) *walk.Bitmap {
	if uri == "" {
		return nil
	}
	code, err := qr.Encode([]byte(uri), qr.M)
	if err != nil {
		log.Println("QR-код для входа:", err)
		return nil
	}
	side := qrMaxSide
	if p.root.ClientBounds().Height < dpiScale(qrChrome)+qrMaxSide {
		side = qrSmallSide
	}
	scale := side / (code.Size + 2*qr.QuietZone)
	if scale < qrMinScale {
		scale = qrMinScale
	}
	bmp, err := walk.NewBitmapFromImage(code.Image(scale))
	if err != nil {
		log.Println("QR-код для входа:", err)
		return nil
	}
	return bmp
}

// startCountdown обновляет срок действия кода раз в countdownInterval,
// пока код показан.
func (p *signInPage) startCountdown() {
	if p.countdown == nil {
		return
	}
	stop := make(chan struct{})
	p.stopTick = stop
	go func() {
		t := time.NewTicker(countdownInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-p.done:
				return
			case <-t.C:
				p.post(func() {
					if p.stopTick == stop {
						p.tick()
					}
				})
			}
		}
	}()
}

func (p *signInPage) stopCountdown() {
	if p.stopTick != nil {
		close(p.stopTick)
		p.stopTick = nil
	}
}

// tick обновляет срок; истёкший код больше не ждём — вход отменяется, и
// finish покажет «Новый код».
func (p *signInPage) tick() {
	left := p.code.MinutesLeft(time.Now())
	setLabel(p.countdown, countdownText(left))
	if left == 0 {
		p.stopCountdown()
		p.canceled = true
		p.cancelBtn.SetEnabled(false)
		p.cancelSignIn()
	}
}

// onOpenClicked — клик по ссылке (или по «Открыть…» без SysLink):
// адрес как прислал Twitch, с кодом. Ошибка — строкой под группой, не
// модально: главный путь всё равно телефон.
func (p *signInPage) onOpenClicked() {
	if err := openURL(p.code.VerificationURI); err != nil {
		log.Println("открыть страницу входа в браузере:", err)
		setLabel(p.note, "Браузер не найден — используйте телефон.")
		return
	}
	setLabel(p.note, "Страница входа открыта в браузере.")
}

// onCancelClicked прерывает ожидание кода; вид сменится, когда signIn
// вернёт app.ErrAuthCanceled (см. finish).
func (p *signInPage) onCancelClicked() {
	if !p.busy {
		return
	}
	log.Println("вход: отменён пользователем")
	p.canceled = true
	p.cancelBtn.SetEnabled(false)
	p.cancelSignIn()
}

// onExpiredCancel — «Отмена» при истёкшем коде: назад к «Войти». Вид
// меняется через очередь: кнопка, чей обработчик выполняется, при смене
// вида уничтожается.
func (p *signInPage) onExpiredCancel() {
	p.post(func() {
		if !p.busy && p.state == signInExpired {
			p.showStart(signInIdle)
		}
	})
}
