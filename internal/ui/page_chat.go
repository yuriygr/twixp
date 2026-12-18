//go:build windows
// +build windows

// Страница чата: сайдбар слева, область чата справа. Строится ровно
// один раз за сессию, сразу после успешного входа (см. applySignIn в
// mainwindow.go) — до входа этому дереву нечего показывать (ни списка
// каналов, ни истории), а строить его заранее ради последующего
// Visible-переключения — тот самый способ навсегда получить виджеты
// нулевого размера, см. подробное объяснение в pagehost.go.
package ui

import (
	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

// buildChatPage — pageFactory для pageHost.show (см. pagehost.go).
// m нужен целиком (а не отдельными callback-полями, как в
// buildSignInPage) — sidebar и chatPane уже сами получают свои
// зависимости через конструкторы в New(), сюда нужны только их
// AssignTo-указатели для declarative-дерева.
func buildChatPage(m *MainWindow) pageFactory {
	// Думаю так будет удобнее
	defaultMargins := declarative.Margins{Left: 2, Top: 2, Right: 2, Bottom: 2}
	return func(parent walk.Container) (*walk.Composite, error) {
		var root *walk.Composite

		err := (declarative.Composite{
			AssignTo: &root,
			Layout:   declarative.HBox{MarginsZero: true, SpacingZero: true},
			Children: []declarative.Widget{
				declarative.Composite{
					MinSize: declarative.Size{Width: 130},
					MaxSize: declarative.Size{Width: 130},
					Layout:  declarative.VBox{MarginsZero: true, SpacingZero: true},
					Children: []declarative.Widget{
						declarative.Composite{
							// Небольшой отступ (пара пикселей) — без него
							// кнопка утыкается прямо в край окна, выглядит
							// некрасиво.
							Layout: declarative.HBox{Margins: defaultMargins},
							Children: []declarative.Widget{
								declarative.PushButton{
									AssignTo:  &m.sidebar.addChannelBtn,
									Text:      "Добавить канал",
									OnClicked: m.sidebar.onAddChannelClicked,
								},
							},
						},
						declarative.TableView{
							AssignTo:              &m.sidebar.view,
							Model:                 m.sidebar.model,
							HeaderHidden:          true,
							LastColumnStretched:   true,
							Columns:               []declarative.TableViewColumn{{}},
							OnCurrentIndexChanged: m.sidebar.onSidebarSelectionChanged,
							OnMouseDown:           m.sidebar.onSidebarMouseDown,
							ContextMenuItems: []declarative.MenuItem{
								declarative.Action{
									Text:        "Информация о канале",
									OnTriggered: m.sidebar.onChannelInfoClicked,
								},
								declarative.Separator{},
								declarative.Action{
									Text:        "Удалить чат",
									OnTriggered: m.sidebar.onDeleteChannelClicked,
								},
							},
						},
						declarative.Composite{
							// Тот же отступ, что и у "Добавить канал" сверху —
							// просто симметрично, без специальной причины
							// именно под таким же значением.
							Layout: declarative.HBox{Margins: defaultMargins},
							Children: []declarative.Widget{
								declarative.PushButton{
									Text: "Настройки",
									// m.onSettingsClicked, а не через sidebar — сама
									// кнопка расположена в колонке сайдбара только
									// географически, к списку каналов как таковому
									// не относится, поэтому и не заведена как метод
									// sidebar (в отличие от onAddChannelClicked).
									OnClicked: m.onSettingsClicked,
								},
							},
						},
					},
				},
				declarative.Composite{
					Layout: declarative.VBox{MarginsZero: true, SpacingZero: true},
					Children: []declarative.Widget{
						declarative.CustomWidget{
							AssignTo: &m.chatPane.chatWidget,
							Paint:    m.chatPane.view.paint,
							// PaintBuffered — paint() рисует в
							// offscreen-битмап, walk переносит кадр на
							// экран одним BitBlt и сам гасит
							// WM_ERASEBKGND: без этого на каждое
							// сообщение было видно мерцание.
							PaintMode: declarative.PaintBuffered,
							// WS_VSCROLL — declarative.CustomWidget не
							// даёт декларативного способа добавить
							// скроллбар; chatView сам сабклассит
							// WM_VSCROLL, см. chatview.go.
							Style: win.WS_VSCROLL,
						},
						// Полоса режимов чата ("Только смайлики · ...") —
						// одна строка мелкого серого текста с минимальными
						// отступами, заметно ниже replyBanner ниже (там
						// ещё и кнопка отмены). Скрыта, пока у канала нет
						// ограничений, см. chatPane.updateModeBar.
						declarative.Composite{
							AssignTo: &m.chatPane.modeBar,
							Visible:  false,
							Layout: declarative.HBox{
								Margins:     declarative.Margins{Left: 4, Top: 0, Right: 4, Bottom: 1},
								SpacingZero: true,
							},
							Children: []declarative.Widget{
								declarative.Label{
									AssignTo:  &m.chatPane.modeLabel,
									TextColor: walk.RGB(96, 96, 96),
								},
							},
						},
						// Плашка отказа Twitch в отправке — та же тонкая
						// строка, что и режимы, плюс маленькая «×». Скрыта,
						// пока показанному каналу нечего сообщить, см.
						// chatPane.updateDropBar.
						declarative.Composite{
							AssignTo: &m.chatPane.dropBar,
							Visible:  false,
							Layout: declarative.HBox{
								Margins:     declarative.Margins{Left: 4, Top: 0, Right: 2, Bottom: 1},
								SpacingZero: true,
							},
							Children: []declarative.Widget{
								declarative.Label{
									AssignTo:  &m.chatPane.dropLabel,
									TextColor: walk.RGB(160, 0, 0),
								},
								declarative.PushButton{
									Text:      "×",
									MaxSize:   declarative.Size{Width: 20, Height: 18},
									OnClicked: m.chatPane.onCloseDropClicked,
								},
							},
						},
						declarative.Composite{
							AssignTo: &m.chatPane.replyBanner,
							Visible:  false,
							Layout:   declarative.HBox{Margins: defaultMargins},
							Children: []declarative.Widget{
								declarative.Label{
									AssignTo: &m.chatPane.replyLabel,
								},
								declarative.PushButton{
									Text:      "×",
									MaxSize:   declarative.Size{Width: 24},
									OnClicked: m.chatPane.onCancelReplyClicked,
								},
							},
						},
						declarative.Composite{
							// Небольшой отступ (пара пикселей) — без него
							// кнопка "Отправить" утыкается прямо в край
							// окна, выглядит некрасиво.
							Layout: declarative.HBox{Margins: defaultMargins},
							Children: []declarative.Widget{
								declarative.LineEdit{
									AssignTo:      &m.chatPane.input,
									OnKeyDown:     m.chatPane.onInputKeyDown,
									OnTextChanged: m.chatPane.onInputTextChanged,
								},
								declarative.PushButton{
									Text:      "Отправить",
									OnClicked: m.chatPane.onSendClicked,
								},
							},
						},
					},
				},
			},
		}).Create(declarative.NewBuilder(parent))
		if err != nil {
			return nil, err
		}

		// Всё ниже требует уже созданных hwnd: нативная рамка списка
		// каналов (см. nativeClientEdge), сабкласс и ресурсы чата (см.
		// chatView.attach), попап "@" с owner'ом — главным окном (см.
		// popup_mention.go).
		nativeClientEdge(m.sidebar.view)
		m.chatPane.view.attach(m.chatPane.chatWidget)
		m.chatPane.attachMentionPopup(m.window.Handle())

		return root, nil
	}
}
