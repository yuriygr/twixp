//go:build windows
// +build windows

package ui

import (
	"log"
	"net/url"
	"strings"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"

	"twixp/internal/domain"
)

// Общий каркас информационных окон ("Профиль пользователя", "Информация о
// канале") и диалога добавления канала.
//
// Информационные окна — только walk.Dialog (declarative.Dialog + Run), а
// не walk.MsgBox. В пиненной версии lxn/walk функции из Synchronize
// выполняет собственный цикл сообщений walk (FormBase.mainLoop →
// runSynchronized), а MsgBox — системный MessageBox со своим циклом без
// этого вызова: пока он открыт, обновления из фоновых горутин (в том числе
// новые сообщения чата) копятся в очереди и не показываются.

// profileAvatarSize — сторона квадрата под аватарку в окнах.
const profileAvatarSize = 72

// dialogLife — жизненный цикл окна для фоновых загрузок: к моменту ответа
// сети окно могли закрыть, и трогать его виджеты после этого нельзя.
// Вся работа с полем closed — в UI-потоке, поэтому блокировки не нужны.
type dialogLife struct {
	owner  *walk.MainWindow
	closed bool
}

func newDialogLife(owner *walk.MainWindow) *dialogLife { return &dialogLife{owner: owner} }

// post выполняет f в UI-потоке, если окно к тому времени ещё открыто.
func (l *dialogLife) post(f func()) {
	l.owner.Synchronize(func() {
		if !l.closed {
			f()
		}
	})
}

// finish отмечает окно закрытым; вызывать сразу после dlg.Run().
func (l *dialogLife) finish() { l.closed = true }

// avatarBox — аватарка в окне: заглушка, пока настоящая качается (чтобы
// на её месте не зияла пустота, которая потом резко заполняется), затем
// загруженная картинка. Владеет обоими bitmap'ами и освобождает их в
// dispose — после закрытия окна.
type avatarBox struct {
	view        *walk.ImageView
	placeholder *walk.Bitmap // nil, если создать не удалось: будет просто пустое место
	loaded      *walk.Bitmap
}

func newAvatarBox() *avatarBox {
	a := &avatarBox{}
	if bmp, err := walk.NewBitmapFromImage(domain.PlaceholderAvatar(profileAvatarSize)); err == nil {
		a.placeholder = bmp
	} else {
		log.Println("заглушка аватарки:", err)
	}
	return a
}

// widget — ImageView фиксированного размера с заглушкой.
func (a *avatarBox) widget() declarative.Widget {
	var image walk.Image // nil-интерфейс, а не (*Bitmap)(nil) внутри интерфейса
	if a.placeholder != nil {
		image = a.placeholder
	}
	size := declarative.Size{Width: profileAvatarSize, Height: profileAvatarSize}
	return declarative.ImageView{
		AssignTo: &a.view,
		Image:    image,
		Mode:     declarative.ImageViewModeCenter,
		MinSize:  size,
		MaxSize:  size,
	}
}

// load скачивает аватарку и показывает её вместо заглушки. Блокирующий
// вызов — звать из фоновой горутины. Ошибки некритичны: остаётся заглушка.
// what — подпись для лога.
func (a *avatarBox) load(life *dialogLife, fetch ImageFetcher, avatarURL, what string) {
	if avatarURL == "" || fetch == nil {
		return
	}

	img, err := fetch(avatarURL)
	if err != nil {
		log.Printf("аватарка %s: %v", what, err)
		return
	}

	life.post(func() {
		// Bitmap — это GDI, создаём в UI-потоке.
		bmp, err := walk.NewBitmapFromImage(domain.ResizeNearest(img, profileAvatarSize))
		if err != nil {
			log.Printf("аватарка %s: %v", what, err)
			return
		}
		a.loaded = bmp
		a.view.SetImage(bmp)
	})
}

// dispose освобождает GDI-объекты. Безопасно именно здесь: окно закрыто, а
// ImageView, в отличие от TableView, не кэширует картинки по адресу.
func (a *avatarBox) dispose() {
	if a.loaded != nil {
		a.loaded.Dispose()
	}
	if a.placeholder != nil {
		a.placeholder.Dispose()
	}
}

// avatarHeader — шапка окна: аватарка слева, справа имя (жирным, цветом
// nameColor; нулевой Color — чёрный) и строки rows под ним.
func avatarHeader(avatar *avatarBox, name string, nameColor walk.Color, rows ...declarative.Widget) declarative.Widget {
	column := []declarative.Widget{
		declarative.Label{
			Text:      name,
			TextColor: nameColor,
			Font:      declarative.Font{Family: "Tahoma", PointSize: 11, Bold: true},
		},
	}
	column = append(column, rows...)
	column = append(column, declarative.VSpacer{})

	return declarative.Composite{
		Layout: declarative.HBox{MarginsZero: true},
		Children: []declarative.Widget{
			avatar.widget(),
			declarative.Composite{
				Layout:   declarative.VBox{MarginsZero: true},
				Children: column,
			},
		},
	}
}

// readOnlyBox — прокручиваемое поле только для чтения. Оно видно с самого
// начала, а не появляется по готовности данных: иначе окну пришлось бы
// вырасти, и это заметный скачок.
func readOnlyBox(assign **walk.TextEdit, height int, text string) declarative.Widget {
	return declarative.TextEdit{
		AssignTo: assign,
		ReadOnly: true,
		VScroll:  true,
		Text:     text,
		MinSize:  declarative.Size{Height: height},
	}
}

// buttonRow — ряд кнопок, прижатый вправо.
func buttonRow(buttons ...declarative.Widget) declarative.Widget {
	return declarative.Composite{
		Layout:   declarative.HBox{MarginsZero: true},
		Children: append([]declarative.Widget{declarative.HSpacer{}}, buttons...),
	}
}

// setDescription выводит описание профиля или канала; пустое заменяет
// надписью, чтобы поле не казалось незагруженным.
func setDescription(edit *walk.TextEdit, description string) {
	desc := strings.TrimSpace(description)
	if desc == "" {
		desc = "Нет описания"
	}
	edit.SetText(textEditText(desc))
}

// textEditText приводит переводы строк к виду, который ждёт walk.TextEdit
// ("\r\n" вместо "\n", с которым приходят тексты из Twitch и domain).
func textEditText(s string) string {
	return strings.Replace(s, "\n", "\r\n", -1)
}

// openChannelPage открывает страницу канала на twitch.tv в браузере.
func openChannelPage(login string) {
	if login == "" {
		return
	}
	if err := openURL("https://www.twitch.tv/" + url.PathEscape(login)); err != nil {
		log.Println("открыть страницу в браузере:", err)
	}
}
