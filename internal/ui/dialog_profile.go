//go:build windows
// +build windows

package ui

import (
	"log"
	"strings"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// profileDialogData — всё, что нужно окну профиля. line — сообщение, по
// которому кликнули: оттуда берётся то, что известно сразу, без сети (имя,
// цвет, бейджи), чтобы окно открывалось мгновенно и не пустым.
type profileDialogData struct {
	line         chatLine
	resolveBadge func(domain.Badge) *walk.Bitmap
	twitch       app.TwitchAPI
	fetchImage   ImageFetcher
}

// showProfileDialog показывает модальное окно "Профиль пользователя":
// сразу то, что известно из сообщения, а данные из API (тип канала, возраст
// аккаунта, описание, аватарка) подгружает в фоне и дорисовывает.
func showProfileDialog(owner *walk.MainWindow, d profileDialogData) {
	var (
		dlg       *walk.Dialog
		closeBtn  *walk.PushButton
		typeLabel *walk.Label
		ageLabel  *walk.Label
		descEdit  *walk.TextEdit
	)

	line := d.line
	life := newDialogLife(owner)
	avatar := newAvatarBox()

	// Бейджи — полоса одних иконок, как в вебе Twitch. Названия в окне не
	// пишем (бейджей бывает много), они — в подсказке над полосой.
	var (
		icons  []walk.Image
		titles []string
	)
	for _, b := range line.Badges {
		titles = append(titles, domain.BadgeTitle(b.Name))
		if d.resolveBadge == nil {
			continue
		}
		// Иконка могла ещё не загрузиться (nil) — такой бейдж пропускаем.
		if bmp := d.resolveBadge(b); bmp != nil {
			icons = append(icons, bmp)
		}
	}

	children := []declarative.Widget{
		avatarHeader(avatar, line.Author, line.Color, // имя — цветом ника, как в чате
			declarative.Label{Text: "@" + line.AuthorLogin},
			declarative.Label{AssignTo: &typeLabel, Visible: false},
			declarative.Label{AssignTo: &ageLabel, Text: "Загрузка…"},
		),
	}

	switch {
	case len(icons) > 0:
		children = append(children, newBadgeStrip(icons, strings.Join(titles, ", ")))
	case len(titles) > 0:
		// Бейджи есть, но ни одна иконка не загрузилась (нет сети) —
		// хотя бы названиями, чтобы информация не пропала.
		children = append(children, declarative.Label{Text: labelText(strings.Join(titles, ", "))})
	}

	children = append(children,
		readOnlyBox(&descEdit, 70, ""),
		buttonRow(
			declarative.PushButton{
				Text:      "Открыть на Twitch",
				OnClicked: func() { openChannelPage(line.AuthorLogin) },
			},
			declarative.PushButton{
				AssignTo:  &closeBtn,
				Text:      "Закрыть",
				OnClicked: func() { dlg.Accept() },
			},
		),
	)

	err := (declarative.Dialog{
		AssignTo:      &dlg,
		Icon:          appIcon(),
		Title:         "Профиль: " + line.Author,
		MinSize:       declarative.Size{Width: 360},
		Layout:        declarative.VBox{},
		DefaultButton: &closeBtn,
		CancelButton:  &closeBtn,
		Children:      children,
	}).Create(owner)
	if err != nil {
		log.Println("окно профиля:", err)
		avatar.dispose()
		return
	}

	// Данные из API — в фоне; окно к этому моменту уже на экране.
	go func() {
		profile, err := d.twitch.GetUserProfile(line.AuthorID)
		if err != nil {
			log.Printf("профиль %s: %v", line.AuthorLogin, err)
			life.post(func() { ageLabel.SetText("Не удалось загрузить профиль") })
			return
		}

		life.post(func() {
			if label := profile.BroadcasterLabel(); label != "" {
				typeLabel.SetText(label)
				typeLabel.SetVisible(true)
			}

			// Нет даты — строку про возраст не показываем, а не оставляем "Загрузка…".
			age := domain.AccountAgeText(profile.CreatedAt, time.Now())
			ageLabel.SetText(age)
			ageLabel.SetVisible(age != "")

			setDescription(descEdit, profile.Description)
		})

		avatar.load(life, d.fetchImage, profile.AvatarURL, line.AuthorLogin)
	}()

	runModal(owner, dlg)

	life.finish()
	avatar.dispose()
}
