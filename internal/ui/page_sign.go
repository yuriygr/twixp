//go:build windows
// +build windows

// Страница входа. Показывается вместо страницы чата (см. pagehost.go),
// когда тихий вход по сохранённому токену не удался — см.
// MainWindow.EnsureSignedIn. Это обычная страница, а не модальный
// диалог: на Eee PC (800×480) окно может открыться частично за краем
// экрана, и модальный диалог на всё время входа не дал бы его
// перетащить.
//
// У страницы два вида: стартовый (заголовок, пояснение, кнопка) и
// панель с кодом (QR слева, шаги справа). Виды не прячутся, а строятся
// заново во вложенном pageHost — по той же причине, что и страницы окна:
// виджет, скрытый при первой раскладке, в этой версии walk остаётся
// нулевого размера.
//
// Браузера на машине может не быть, поэтому главный путь — телефон: QR
// с адресом подтверждения или короткий адрес и код для ручного ввода.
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
	signInExpired                       // код истёк, кнопка «Получить новый код»
)

// countdownInterval — как часто обновлять «Код действует ещё N мин.».
const countdownInterval = 15 * time.Second

// Размер QR-кода: сторона не больше qrMaxSide пикселей (qrSmallSide, если
// страница ниже qrSmallBelow), масштаб целый и не меньше qrMinScale —
// иначе модули сливаются и камера код не прочтёт.
const (
	qrMaxSide    = 165
	qrSmallSide  = 125
	qrSmallBelow = 330
	qrMinScale   = 2
)

// codeFont — код крупно и моноширинно, чтобы не путать 0/O, 1/I. Lucida
// Console есть в любой XP; без неё GDI подберёт замену.
var codeFont = declarative.Font{Family: "Lucida Console", PointSize: 20}

var titleFont = declarative.Font{Family: "Tahoma", PointSize: 12, Bold: true}

// noteSize — гарантированный размер строки подсказки под шагами. Она
// создаётся пустой, а пустой Label walk меряет как {0, 0} и после
// SetText не пересчитывает (calculateTextSize в vendor lxn/walk,
// window.go) — без MinSize текст не появился бы.
var noteSize = declarative.Size{Width: 300, Height: 16}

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

	code domain.DeviceCode
	qr   *walk.Bitmap // QR текущего кода; nil — не построен

	signInBtn *walk.PushButton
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

// disposeImages освобождает QR. Вызывать, когда виджеты страницы уже
// уничтожены: ImageView не кэширует картинку по адресу, но рисует её до
// своего уничтожения.
func (p *signInPage) disposeImages() {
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

// show заменяет вид страницы. Ошибка построения (баг в дереве виджетов)
// оставляет прежний вид.
func (p *signInPage) show(state signInState, view func(**walk.Composite) declarative.Widget) bool {
	err := p.views.show(func(parent walk.Container) (*walk.Composite, error) {
		var c *walk.Composite
		if err := view(&c).Create(declarative.NewBuilder(parent)); err != nil {
			return nil, err
		}
		return c, nil
	})
	if err != nil {
		log.Println("страница входа:", err)
		return false
	}
	p.state = state
	return true
}

// showStart показывает стартовый вид и освобождает QR прежнего кода.
func (p *signInPage) showStart(state signInState) {
	p.stopCountdown()
	p.countdown, p.note, p.cancelBtn = nil, nil, nil
	p.show(state, func(c **walk.Composite) declarative.Widget { return p.startView(c, state) })
	if p.state != signInCode {
		p.disposeImages()
	}
}

// centered — виджет по центру строки: VBox растягивает прямых детей на
// всю ширину, а HBox с распорками по бокам — нет.
func centered(w declarative.Widget) declarative.Widget {
	return declarative.Composite{
		Layout:   declarative.HBox{MarginsZero: true},
		Children: []declarative.Widget{declarative.HSpacer{}, w, declarative.HSpacer{}},
	}
}

func (p *signInPage) startView(assign **walk.Composite, state signInState) declarative.Widget {
	status := ""
	button := "Войти"
	enabled := true
	switch state {
	case signInRequesting:
		status = "Запрашиваем код у Twitch…"
		enabled = false
	case signInWaiting:
		status = "Нет связи с Twitch, повторяем…"
		enabled = false
	case signInExpired:
		status = "Код истёк — получите новый."
		button = "Получить новый код"
	}

	rows := []declarative.Widget{
		declarative.VSpacer{},
		centered(declarative.Label{Text: "Вход в Twitch", Font: titleFont}),
		centered(declarative.Label{Text: "Чтобы читать чаты и писать в них, войдите через аккаунт Twitch."}),
	}
	if status != "" {
		rows = append(rows, centered(declarative.Label{Text: status}))
	}
	rows = append(rows,
		centered(declarative.PushButton{
			AssignTo:  &p.signInBtn,
			Text:      button,
			Enabled:   enabled,
			OnClicked: p.onSignInClicked,
		}),
		declarative.VSpacer{},
	)
	return declarative.Composite{
		AssignTo: assign,
		Layout:   declarative.VBox{},
		Children: rows,
	}
}

func (p *signInPage) codeView(assign **walk.Composite) declarative.Widget {
	short := labelText(p.code.ShortVerificationURI())

	var steps []declarative.Widget
	if p.qr != nil {
		steps = append(steps,
			declarative.Label{Text: "1. Наведите камеру телефона на QR-код —"},
			declarative.Label{Text: "    или откройте " + short},
		)
	} else {
		steps = append(steps, declarative.Label{Text: "1. Откройте " + short})
	}
	steps = append(steps,
		declarative.Label{Text: "    на телефоне или другом компьютере."},
		declarative.Label{Text: "2. Введите код:"},
		declarative.Composite{
			Layout: declarative.HBox{MarginsZero: true},
			Children: []declarative.Widget{
				declarative.Label{Text: labelText(p.code.UserCode), Font: codeFont},
				declarative.PushButton{Text: "Копировать", OnClicked: p.onCopyClicked},
				declarative.HSpacer{},
			},
		},
		declarative.Label{Text: "3. Подтвердите вход — окно продолжит само."},
	)
	if left := p.code.MinutesLeft(time.Now()); left >= 0 {
		steps = append(steps, declarative.Label{AssignTo: &p.countdown, Text: countdownText(left)})
	}
	steps = append(steps,
		declarative.Label{AssignTo: &p.note, MinSize: noteSize},
		declarative.VSpacer{},
	)

	var panel []declarative.Widget
	if p.qr != nil {
		s := p.qr.Size()
		size := declarative.Size{Width: s.Width, Height: s.Height}
		panel = append(panel, declarative.Composite{
			Layout: declarative.VBox{MarginsZero: true},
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
		Layout:   declarative.VBox{MarginsZero: true},
		Children: steps,
	})

	return declarative.Composite{
		AssignTo: assign,
		Layout:   declarative.VBox{},
		Children: []declarative.Widget{
			declarative.VSpacer{},
			centered(declarative.Composite{
				Layout: declarative.VBox{MarginsZero: true},
				Children: []declarative.Widget{
					declarative.Label{Text: "Вход в Twitch", Font: titleFont},
					declarative.Composite{
						Layout:   declarative.HBox{MarginsZero: true, Spacing: 12},
						Children: panel,
					},
					declarative.Composite{
						Layout: declarative.HBox{MarginsZero: true},
						Children: []declarative.Widget{
							declarative.PushButton{Text: "Открыть в браузере", OnClicked: p.onOpenClicked},
							declarative.PushButton{AssignTo: &p.cancelBtn, Text: "Отмена", OnClicked: p.onCancelClicked},
							declarative.HSpacer{},
						},
					},
				},
			}),
			declarative.VSpacer{},
		},
	}
}

// countdownText — строка срока действия кода; left — целые минуты
// (domain.DeviceCode.MinutesLeft).
func countdownText(left int) string {
	if left <= 0 {
		return "Код истёк."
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
	p.disposeImages()
	p.qr = p.buildQR(code.VerificationURI)
	if !p.show(signInCode, p.codeView) {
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
	if p.root.ClientBounds().Height < qrSmallBelow {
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
// finish покажет «Получить новый код».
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

func (p *signInPage) onCopyClicked() {
	// Clear делает окно walk владельцем буфера: SetText без него
	// дописал бы текст к чужим форматам.
	clip := walk.Clipboard()
	err := clip.Clear()
	if err == nil {
		err = clip.SetText(p.code.UserCode)
	}
	if err != nil {
		log.Println("скопировать код входа:", err)
		setLabel(p.note, "Не удалось скопировать — введите код вручную.")
		return
	}
	setLabel(p.note, "Код скопирован.")
}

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
