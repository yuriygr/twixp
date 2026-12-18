//go:build windows
// +build windows

package ui

import (
	"log"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"

	"twixp/internal/domain"
)

// showSettingsDialog показывает модальный диалог настроек — отдельное
// окно (walk.Dialog), а не страница в pagehost: третий вид страницы
// ради одной формы с чекбоксами усложнил бы pagehost без особой нужды,
// а обычный модальный Dialog для настроек — стандартное поведение для
// Windows-приложений этой эпохи в принципе.
//
// current — то, что сейчас действует (см. MainWindow.settings), save —
// куда сохранить, apply — применить изменённое значение немедленно (см.
// MainWindow.applySettings). Изменения применяются сразу, без кнопки
// "Применить" и без отката, а на диск пишутся один раз — при закрытии
// окна любым способом, если что-то поменялось.
func showSettingsDialog(owner walk.Form, current domain.Settings, save SettingsSaver, apply func(domain.Settings)) {
	settings := current // рабочая копия; диалог меняет только свои поля

	// commit применяет текущие значения к виджетам. Сеттеры внутри apply
	// ничего не делают при неизменном значении.
	commit := func() { apply(settings) }

	var dlg *walk.Dialog
	var closeBtn *walk.PushButton

	var showTimestamps, showBadges, highlightMentions *walk.CheckBox
	var showAvatars, mentionAutocomplete, alwaysOnTop *walk.CheckBox
	var fontSize *walk.NumberEdit

	icon := appIcon()

	err := (declarative.Dialog{
		AssignTo:      &dlg,
		Icon:          icon,
		Title:         "Настройки",
		MinSize:       declarative.Size{Width: 300},
		Layout:        declarative.VBox{},
		DefaultButton: &closeBtn,
		CancelButton:  &closeBtn,
		Children: []declarative.Widget{
			declarative.CheckBox{
				AssignTo: &showTimestamps,
				Text:     "Показывать время сообщений",
				Checked:  settings.ShowTimestamps,
				OnCheckedChanged: func() {
					settings.ShowTimestamps = showTimestamps.Checked()
					commit()
				},
			},
			declarative.CheckBox{
				AssignTo: &showBadges,
				Text:     "Показывать бейджики (модератор, VIP, подписка и т.п.)",
				Checked:  settings.ShowBadges,
				OnCheckedChanged: func() {
					settings.ShowBadges = showBadges.Checked()
					commit()
				},
			},
			declarative.CheckBox{
				AssignTo: &highlightMentions,
				Text:     "Подсвечивать упоминания меня",
				Checked:  settings.HighlightMentions,
				OnCheckedChanged: func() {
					settings.HighlightMentions = highlightMentions.Checked()
					commit()
				},
			},
			declarative.CheckBox{
				AssignTo: &showAvatars,
				Text:     "Показывать аватарки в списке каналов",
				Checked:  settings.ShowChannelAvatars,
				OnCheckedChanged: func() {
					settings.ShowChannelAvatars = showAvatars.Checked()
					commit()
				},
			},
			declarative.CheckBox{
				AssignTo: &mentionAutocomplete,
				Text:     "Автодополнение \"@\" при наборе сообщения",
				Checked:  settings.MentionAutocomplete,
				OnCheckedChanged: func() {
					settings.MentionAutocomplete = mentionAutocomplete.Checked()
					commit()
				},
			},
			declarative.CheckBox{
				AssignTo: &alwaysOnTop,
				Text:     "Поверх остальных окон",
				Checked:  settings.AlwaysOnTop,
				OnCheckedChanged: func() {
					settings.AlwaysOnTop = alwaysOnTop.Checked()
					commit()
				},
			},
			declarative.Composite{
				Layout: declarative.HBox{MarginsZero: true},
				Children: []declarative.Widget{
					declarative.Label{Text: "Размер шрифта чата (0 — по умолчанию):"},
					declarative.NumberEdit{
						AssignTo:  &fontSize,
						MinValue:  0,
						MaxValue:  24,
						Decimals:  0,
						Increment: 1,
						Value:     float64(settings.FontSize),
						// Только запоминаем: ValueChanged у NumberEdit
						// приходит на каждую набранную цифру, а смена
						// шрифта пересчитывает раскладку всей истории.
						// Применяется при потере фокуса и при закрытии.
						OnValueChanged: func() {
							settings.FontSize = int(fontSize.Value())
						},
					},
				},
			},
			declarative.PushButton{
				AssignTo:  &closeBtn,
				Text:      "Закрыть",
				OnClicked: func() { dlg.Accept() },
			},
		},
	}).Create(owner)
	if err != nil {
		log.Println("открыть диалог настроек:", err)
		return
	}

	// Потеря фокуса полем размера — момент "закончил печатать" (у
	// NumberEdit в этой версии walk нет OnEditingFinished).
	fontSize.FocusedChanged().Attach(func() {
		if !fontSize.Focused() {
			commit()
		}
	})

	// Все пути закрытия (кнопка, Esc, крестик) идут через WM_CLOSE и
	// Closing: применяем набранный, но не потерявший фокус размер шрифта и
	// сохраняем один раз. Подписка раньше runModal — чтобы тот увидел уже
	// применённое "поверх остальных окон".
	dlg.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		commit()
		if save == nil || settings == current {
			return
		}
		if err := save(settings); err != nil {
			log.Println("сохранить настройки:", err)
		}
	})

	runModal(owner, dlg)
}
