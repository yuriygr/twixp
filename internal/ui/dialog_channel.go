//go:build windows
// +build windows

package ui

import (
	"log"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/walk/declarative"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// Цвета статуса трансляции.
var (
	statusLiveColor    = walk.RGB(0, 128, 0)
	statusOfflineColor = walk.RGB(110, 110, 110)
)

// channelDialogData — всё, что нужно окну канала. channel — то, что о
// канале известно сразу, без сети (ID, логин, имя), чтобы окно открывалось
// мгновенно.
type channelDialogData struct {
	channel    domain.Channel
	viewerID   string // кто смотрит; нужен для статуса подписки
	twitch     app.TwitchAPI
	fetchImage ImageFetcher
}

// showChannelDialog показывает модальное окно "Информация о канале": имя,
// аватарка, тип канала, статус трансляции (на момент открытия окна, не
// обновляется), статус подписки и описание. Данные грузятся в фоне тремя
// независимыми запросами, и каждый дорисовывается по готовности: быстрые
// не ждут медленных, а сбой одного не портит остальное.
func showChannelDialog(owner *walk.MainWindow, d channelDialogData) {
	var (
		dlg         *walk.Dialog
		closeBtn    *walk.PushButton
		statusLabel *walk.Label
		typeLabel   *walk.Label
		streamEdit  *walk.TextEdit
		followLabel *walk.Label
		followBtn   *walk.PushButton
		descEdit    *walk.TextEdit
	)

	channel := d.channel
	title := channel.DisplayName
	if title == "" {
		title = channel.Name
	}

	life := newDialogLife(owner)
	avatar := newAvatarBox()

	// На себя не подписываются, так что для своего канала подписку не
	// запрашиваем.
	isOwn := d.viewerID != "" && d.viewerID == channel.ID
	canCheckFollow := d.viewerID != "" && d.twitch != nil && !isOwn

	followText := ""
	switch {
	case isOwn:
		followText = "Это ваш канал"
	case canCheckFollow:
		followText = "Проверяем подписку…"
	}

	err := (declarative.Dialog{
		AssignTo:      &dlg,
		Icon:          appIcon(),
		Title:         "Канал: " + title,
		MinSize:       declarative.Size{Width: 380},
		Layout:        declarative.VBox{},
		DefaultButton: &closeBtn,
		CancelButton:  &closeBtn,
		Children: []declarative.Widget{
			avatarHeader(avatar, title, 0,
				declarative.Label{Text: "@" + channel.Name},
				declarative.Label{AssignTo: &statusLabel, Text: "Загрузка…", TextColor: statusOfflineColor},
				declarative.Label{AssignTo: &typeLabel, Visible: false},
			),

			// Игра, название, зрители, длительность эфира.
			readOnlyBox(&streamEdit, 54, "Загрузка…"),

			// Подписаться и отписаться из приложения нельзя: Twitch убрал
			// такие запросы из API в 2021 году без замены. Поэтому кнопка
			// открывает страницу канала, где это делается в один клик.
			declarative.Composite{
				Layout: declarative.HBox{MarginsZero: true},
				Children: []declarative.Widget{
					declarative.Label{AssignTo: &followLabel, Text: followText},
					declarative.HSpacer{},
					declarative.PushButton{
						AssignTo: &followBtn,
						Text:     "Открыть на Twitch",
						ToolTipText: "Twitch не позволяет менять подписку из сторонних приложений — " +
							"откроется страница канала",
						OnClicked: func() { openChannelPage(channel.Name) },
					},
				},
			},

			readOnlyBox(&descEdit, 70, ""),

			buttonRow(declarative.PushButton{
				AssignTo:  &closeBtn,
				Text:      "Закрыть",
				OnClicked: func() { dlg.Accept() },
			}),
		},
	}).Create(owner)
	if err != nil {
		log.Println("окно канала:", err)
		avatar.dispose()
		return
	}

	// Описание, тип канала, аватарка.
	if d.twitch != nil {
		go func() {
			profile, err := d.twitch.GetUserProfile(channel.ID)
			if err != nil {
				log.Printf("профиль канала %s: %v", channel.Name, err)
				life.post(func() { descEdit.SetText("Не удалось загрузить описание") })
				return
			}

			life.post(func() {
				if label := profile.BroadcasterLabel(); label != "" {
					typeLabel.SetText(label)
					typeLabel.SetVisible(true)
				}
				setDescription(descEdit, profile.Description)
			})

			avatar.load(life, d.fetchImage, profile.AvatarURL, channel.Name)
		}()

		// Статус трансляции — на момент открытия окна.
		go func() {
			info, err := d.twitch.GetStream(channel.ID)
			if err != nil {
				log.Printf("трансляция %s: %v", channel.Name, err)
			}

			now := time.Now()
			life.post(func() {
				if err != nil {
					statusLabel.SetText("Статус неизвестен")
					streamEdit.SetText("Не удалось узнать, идёт ли трансляция")
					return
				}

				if info.Live {
					statusLabel.SetTextColor(statusLiveColor)
				} else {
					statusLabel.SetTextColor(statusOfflineColor)
				}
				statusLabel.SetText("● " + info.StatusText())
				streamEdit.SetText(textEditText(info.Details(now)))
			})
		}()
	}

	// Подписан ли зритель на канал.
	if canCheckFollow {
		go func() {
			status, err := d.twitch.GetFollowStatus(d.viewerID, channel.ID)
			if err != nil {
				// Вероятная причина — токен выдан до того, как приложению
				// понадобилось право читать подписки.
				log.Printf("подписка на %s: %v", channel.Name, err)
			}

			life.post(func() {
				if err != nil {
					followLabel.SetText("Статус подписки недоступен")
					return
				}

				followLabel.SetText(status.Text())
				if status.Following {
					followBtn.SetText("Отписаться на сайте")
				} else {
					followBtn.SetText("Подписаться на сайте")
				}
			})
		}()
	}

	runModal(owner, dlg)

	life.finish()
	avatar.dispose()
}
