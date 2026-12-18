//go:build windows
// +build windows

// Страница входа. Показывается вместо страницы чата (см. pagehost.go),
// когда тихий вход по сохранённому токену не удался — см.
// MainWindow.EnsureSignedIn.
//
// Раньше это был модальный walk.Dialog поверх MainWindow. Отказались от
// диалога: на реальном железе (Eee PC, экран 800×480) MainWindow может
// открыться сдвинутым за пределы экрана (Windows сама выбирает позицию
// через CW_USEDEFAULT, ничего не гарантируя на экране без запаса) —
// строкой состояния и частью правого края. Сам walk.Dialog в этом
// случае не потерялся бы (Dialog.Show вызывает fitRectToScreen и
// прижимает диалог к видимой рабочей области монитора, см. vendor
// lxn/walk, dialog.go) — но будучи МОДАЛЬНЫМ, он на всё время входа
// блокирует ввод в MainWindow, а значит и не даёт пользователю
// перетащить съехавшее окно на место, пока сам диалог открыт. Обычная
// страница внутри уже видимого (и который в принципе можно перетащить
// в любой момент) MainWindow этой проблемы не создаёт вовсе.
package ui

import (
	"fmt"
	"log"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"

	"twixp/internal/app"
)

// blankDeviceCodeText — заготовка на месте строк device-кода, пока
// реального кода ещё нет.
const blankDeviceCodeText = ""

// deviceCodeLineSize — гарантированный минимальный размер одной строки
// device-кода (см. MinSize у deviceCodeLine ниже). Раньше пытались
// резервировать место текстом-плейсхолдером — не сработало ни по
// высоте (calculateTextSize, см. vendor lxn/walk, window.go, обрезает
// пробелы в конце каждой строки через TrimRight, и GetTextExtentPoint32
// на получившейся ПУСТОЙ строке возвращает {0, 0} по ОБЕИМ осям), ни по
// ширине (с пустым текстом измеренная ширина тоже 0, и оба HSpacer по
// бокам съедают всё место, ничего не оставляя лейблу) — причём после
// SetText реальным текстом это не пересчитывается заново, несмотря на
// updateParentLayout внутри Label.SetText. MinSize по обеим осям не
// зависит от текста вообще — гарантирует размер независимо от того,
// что в лейбле сейчас написано, пустая строка или реальный код.
var deviceCodeLineSize = declarative.Size{Width: 460, Height: 26}

// signInPage — контроллер страницы входа. Не знает про MainWindow:
// ему нужны функция входа и коллбэки, вызываемые в UI-потоке —
// onSuccess после успешного входа и onUnavailable, когда Twitch
// недоступен, а токен сохранён (app.ErrAuthUnavailable). Владелец окон
// и Synchronize — root.Form().
type signInPage struct {
	root      *walk.Composite
	signInBtn *walk.PushButton

	// Три отдельных однострочных лейбла вместо одного многострочного.
	// Многострочный вариант (текст с \r\n) в этой сборке walk рисует
	// вместо переноса строки "тофу"-глиф, и весь текст сжимается в одну
	// обрезанную по ширине строку — эмпирически подтверждено (см.
	// git-историю), причём воспроизводится даже со статическим Text
	// при создании, без единого SetText, так что дело не в SetText, а
	// в самом рендере многострочного STATIC control. Три независимых
	// однострочных лейбла этот вопрос просто обходят — однострочный
	// Label уже доказанно работает (тот же "Войдите через аккаунт
	// Twitch" выше).
	deviceCodeLine1 *walk.Label // "Откройте"
	deviceCodeLine2 *walk.Label // сам URL (verificationURI)
	deviceCodeLine3 *walk.Label // "и введите код: XXXXXXXX"

	signIn        SignIn
	onSuccess     func(Session)
	onUnavailable func()

	// waiting — страница в режиме ожидания связи с Twitch: кнопка
	// выключена, вместо кода — сообщение о повторах.
	waiting bool
}

// deviceCodeLine строит один центрированный ряд для строки device-кода
// — вынесено в функцию, потому что таких рядов теперь три подряд,
// одинаковых по структуре (см. deviceCodeLine1/2/3 выше).
func deviceCodeLine(assignTo **walk.Label) declarative.Widget {
	return declarative.Composite{
		Layout: declarative.HBox{MarginsZero: true},
		Children: []declarative.Widget{
			declarative.HSpacer{},
			declarative.Label{
				AssignTo: assignTo,
				Text:     blankDeviceCodeText,
				MinSize:  deviceCodeLineSize,
				Font:     declarative.Font{PointSize: 14, Bold: true},
			},
			declarative.HSpacer{},
		},
	}
}

func newSignInPage(signIn SignIn, onSuccess func(Session), onUnavailable func()) *signInPage {
	return &signInPage{signIn: signIn, onSuccess: onSuccess, onUnavailable: onUnavailable}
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

// setWaiting переключает режим ожидания связи с Twitch (фоновые повторы
// входа идут в MainWindow.EnsureSignedIn).
func (p *signInPage) setWaiting(waiting bool) {
	p.waiting = waiting
	p.signInBtn.SetEnabled(!waiting)
	if waiting {
		p.setDeviceCodeLines("Нет связи с Twitch", "повторяем…", "")
	} else {
		p.resetDeviceCode()
	}
}

func (p *signInPage) build(parent walk.Container) error {
	return (declarative.Composite{
		AssignTo: &p.root,
		Layout:   declarative.VBox{},
		Children: []declarative.Widget{
			declarative.VSpacer{},
			declarative.Composite{
				// Отдельный Composite с HBox + HSpacer'ами по бокам —
				// самый простой способ в этой версии walk отцентровать
				// содержимое по горизонтали: VBox сам по себе растягивает
				// прямых детей на всю ширину.
				Layout: declarative.HBox{MarginsZero: true},
				Children: []declarative.Widget{
					declarative.HSpacer{},
					declarative.Label{
						Text: "Войдите через аккаунт Twitch",
					},
					declarative.HSpacer{},
				},
			},
			declarative.Composite{
				Layout: declarative.HBox{MarginsZero: true},
				Children: []declarative.Widget{
					declarative.HSpacer{},
					declarative.PushButton{
						AssignTo:  &p.signInBtn,
						Text:      "Войти",
						OnClicked: p.onSignInClicked,
					},
					declarative.HSpacer{},
				},
			},
			deviceCodeLine(&p.deviceCodeLine1),
			deviceCodeLine(&p.deviceCodeLine2),
			deviceCodeLine(&p.deviceCodeLine3),
			declarative.VSpacer{},
		},
	}).Create(declarative.NewBuilder(parent))
}

// resetDeviceCode прячет код с прошлой попытки (если она была) —
// вызывается и перед новой попыткой, и при ошибке.
func (p *signInPage) resetDeviceCode() {
	p.setDeviceCodeLines(blankDeviceCodeText, blankDeviceCodeText, blankDeviceCodeText)
}

// setDeviceCodeLines выводит три строки под кнопкой. SetText сам не
// гарантирует перерисовку: updateParentLayout в Label.SetText (vendor
// lxn/walk, label.go) пропускает перепозиционирование при неизменных
// Bounds, а размер у строк фиксирован (deviceCodeLineSize), поэтому
// Invalidate явный.
func (p *signInPage) setDeviceCodeLines(l1, l2, l3 string) {
	for _, pair := range []struct {
		label *walk.Label
		text  string
	}{{p.deviceCodeLine1, l1}, {p.deviceCodeLine2, l2}, {p.deviceCodeLine3, l3}} {
		pair.label.SetText(labelText(pair.text))
		pair.label.Invalidate()
	}
}

func (p *signInPage) onSignInClicked() {
	log.Println("нажата кнопка \"Войти\"")
	p.signInBtn.SetEnabled(false)
	p.resetDeviceCode()
	go p.interactiveSignIn()
}

func (p *signInPage) interactiveSignIn() {
	// -H windowsgui — без консоли, некуда деть стандартный вывод паники
	// Go при крахе горутины; без recover тут любая паника молча
	// убивает весь процесс, не оставляя вообще никакого следа. Лучше
	// потерять эту попытку входа, залогировать и дать пользователю
	// нажать "Войти" ещё раз, чем без объяснений закрыть всё окно.
	defer func() {
		if r := recover(); r != nil {
			log.Println("вход: паника:", r)
			p.root.Synchronize(func() { p.showError(fmt.Sprint(r)) })
		}
	}()

	log.Println("вход: запрашиваю device code")
	result, err := p.signIn(func(userCode, verificationURI string) {
		log.Println("вход: получен device code, показываю пользователю")
		p.root.Synchronize(func() {
			p.setDeviceCodeLines("Откройте", verificationURI, "и введите код: "+userCode)
		})
	})

	p.root.Synchronize(func() {
		log.Println("вход: signIn вернулся, err =", err)
		switch {
		case err == app.ErrAuthUnavailable:
			if p.onUnavailable != nil {
				p.onUnavailable()
			}
		case err != nil:
			p.showError(err.Error())
		default:
			p.onSuccess(result)
		}
	})
}

// showError сообщает об ошибке входа обычным окном walk (не MsgBox, см.
// dialog_common.go) и возвращает страницу в исходное состояние.
func (p *signInPage) showError(text string) {
	p.resetDeviceCode()
	messageDialog(p.root.Form(), "Не удалось войти", text)
	p.signInBtn.SetEnabled(true)
}
