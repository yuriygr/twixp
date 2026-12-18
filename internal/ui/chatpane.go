//go:build windows
// +build windows

package ui

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/lxn/walk"
	"github.com/lxn/win"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// maxHistoryLines — сколько сообщений истории держим на канал.
// historyTrimBatch — на сколько лишних сообщений даём накопиться
// сверху maxHistoryLines, прежде чем обрезать разом до maxHistoryLines.
// Без этого запаса, один раз упёршись в потолок, обрезка (а с ней —
// полный пересчёт раскладки chatView для активного канала, см.
// appendMessage) происходила бы на КАЖДОМ следующем сообщении — не то,
// чего хочется на 630МГц Celeron в шумном чате.
const (
	maxHistoryLines  = 500
	historyTrimBatch = 200

	// maxChattersPerChannel — сколько уникальных авторов помним на канал
	// для автодополнения "@" (см. domain.ChatterSet). 2000 — с большим
	// запасом хватает на активный чат, а память на канал остаётся в
	// пределах сотен килобайт.
	maxChattersPerChannel = 2000
)

// chatPane — область чата справа: история сообщений и поле ввода. Не
// знает ничего про сайдбар или про то, как каналы туда попадают —
// только про то, что сейчас показано (displayedChannelID) и что нужно
// слушать в фоне (ensureWatching, вызывается снаружи). Сама отрисовка
// (цвета, перенос строк, скролл) — в chatView (chatview.go); chatPane
// отвечает только за данные: историю по каналам и её обрезку.
type chatPane struct {
	view  *chatView
	input *walk.LineEdit

	// chatWidget — сам *walk.CustomWidget зоны чата, приходит сюда через
	// AssignTo в declarative-дереве (см. page_chat.go) и дальше просто
	// передаётся в view.attach(chatWidget) и наружу в mainwindow.go
	// (redrawClientEdges) — так и AssignTo, и внешним пользователям не
	// нужно лезть в chatPane.view.widget, внутреннее поле chatView.
	chatWidget *walk.CustomWidget

	// replyBanner/replyLabel — строка над полем ввода "Ответ Х: текст"
	// с кнопкой отмены, видна только пока идёт ответ (см. startReply/
	// cancelReply). AssignTo из declarative-дерева в build().
	replyBanner *walk.Composite
	replyLabel  *walk.Label

	// modeBar/modeLabel — тонкая строка над полем ввода с активными
	// режимами чата канала ("Только смайлики · Медленный режим: 30 с"),
	// скрыта, когда ограничений нет (см. updateModeBar). Намеренно без
	// кнопок и отступов — заметно ниже replyBanner: это справочная
	// подпись, а не элемент управления. AssignTo из declarative-дерева
	// в build().
	modeBar   *walk.Composite
	modeLabel *walk.Label

	// dropBar/dropLabel — строка «Сообщение не отправлено: …» над полем
	// ввода, когда Twitch отклонил отправку (бан, таймаут, режим чата,
	// AutoMod). Скрыта, если показанному каналу нечего сообщить (см.
	// updateDropBar). AssignTo из declarative-дерева в build().
	dropBar   *walk.Composite
	dropLabel *walk.Label

	window *walk.MainWindow // для Synchronize из горутин; выставляется в New() после build()
	status statusReporter

	// session — рабочая сессия, доступ к Twitch и вошедший пользователь
	// (см. Session). nil, пока не выполнен успешный вход, — единственный
	// признак "вход ещё не выполнен"; ensureBadgeCatalog в этом случае
	// просто ничего не делает, бейджи молча не подсвечиваются, а не падают.
	session *Session

	// history — накопленные строки чата по каждому каналу (по ID),
	// независимо от того, показан ли он сейчас. У каждого канала своя
	// история, а chatView просто отображает историю того канала,
	// который сейчас выбран (см. showChannel). Обрезается до
	// maxHistoryLines с запасом historyTrimBatch (см. appendMessage) —
	// иначе на слабом железе долгая сессия в шумном чате съест память
	// без ограничений.
	history map[string][]chatLine

	// watching — по каждому открытому каналу: номер поколения активного
	// watchMessages (0 — нет активного читателя; отсутствие ключа даёт
	// тот же 0 по умолчанию, так что оба случая проверяются одним
	// сравнением, см. watchMessages). Каждый ensureWatching для канала
	// без активного читателя увеличивает nextWatchGen и запускает новую
	// горутину именно с этим номером; watchMessages в конце удаляет
	// свою запись только если она СОВПАДАЕТ с номером, с которым эта
	// горутина была запущена — иначе более новый читатель (уже
	// запущенный для того же канала, пока прежняя горутина ещё
	// дочитывала закрывающийся канал) потерял бы свою запись из-за
	// куда более старой, просто отставшей горутины. Классический приём
	// против ABA — одного bool тут недостаточно: быстрое "закрыть
	// канал → сразу открыть тот же самый" создаёт ровно такую гонку.
	watching map[string]uint64

	// nextWatchGen — счётчик для watching. Общий на все каналы (не
	// нужно по счётчику на канал — важна уникальность среди ВСЕХ
	// когда-либо запущенных читателей, а не в рамках одного канала).
	nextWatchGen uint64

	// fetchIcon — общий с sidebar способ "скачать+декодировать картинку
	// по URL" (см. ui.ImageFetcher), здесь используется только для
	// иконок бейджей (см. resolveChatBadge/ensureBadgeIcon).
	fetchIcon ImageFetcher

	// badgeURLs — кэш каталога бейджей по каждому каналу (по ID):
	// какой URL соответствует паре (set_id, id) бейджа. Тянется из
	// Twitch один раз на канал (см. ensureBadgeCatalog) — Helix
	// дёргать на каждое сообщение незачем, набор бейджей канала меняется
	// не чаще, чем раз в сессию. Тут только бейджи САМОГО канала
	// (кастомные уровни подписки и т.п.) — общие для всех каналов
	// (модератор, Prime и т.п.) лежат отдельно, в globalBadges.
	badgeURLs map[string]map[domain.Badge]string
	// badgeURLsInFlight — какие каналы (по ID) прямо сейчас в процессе
	// первой загрузки каталога — тот же приём, что avatarsInFlight в
	// sidebar.go: см. pendingSet/fetchOnce в asyncfetch.go. Без него
	// повторный reload успел бы запустить вторую параллельную загрузку
	// одного и того же каталога.
	badgeURLsInFlight pendingSet

	// globalBadges — общий для всех каналов каталог (модератор, Prime,
	// турбо и т.п. — одна и та же картинка везде), загружается один раз
	// за сессию сразу после входа (см. setSession), а не
	// лениво по требованию — раз он всё равно понадобится почти сразу
	// на любом канале, разумно не ждать первого повода. nil, пока не
	// подтянулся (или пока не выполнен вход) — badgeImageURL в этом
	// случае просто ищет только по каталогу канала.
	globalBadges map[domain.Badge]string

	// badgeIcons — кэш уже скачанных иконок бейджей по URL картинки (а
	// не по каналу): глобальные бейджи одинаковы во всех каналах.
	badgeIcons map[string]badgeIcon
	// badgeIconsInFlight — какие иконки прямо сейчас грузятся.
	badgeIconsInFlight pendingSet
	// badgeFailures — неудавшиеся загрузки иконок: до retryAt повторно не
	// пробуем (без сети или на 404 иначе каждая отрисовка порождала бы
	// запрос и строку в журнале).
	badgeFailures map[string]fetchFailure
	// badgeWanted — иконки, которых не хватило при последней отрисовке.
	// paint сеть не трогает: загрузка ставится в очередь после отрисовки
	// (см. requestBadgeIcons).
	badgeWanted         map[string]bool
	badgeFetchScheduled bool

	// closed — приложение завершается: события из фоновых горутин больше
	// не применяются.
	closed bool

	// displayedChannelID — какой канал сейчас показан в view. Единственный
	// источник правды: workspace.Active() после ChatWorkspace.Remove уже
	// не знает про удалённый канал, а forget ещё должен решить, чистить ли
	// видимую область.
	displayedChannelID string

	// modes — последние известные режимы чата по каналам (см.
	// app.ChatReader.ChatModes). Нулевое значение/отсутствие записи —
	// "ограничений нет или пока не знаем", плашки тогда не показываются.
	// Только из UI-потока.
	modes map[string]domain.ChatModes

	// drops — текст плашки отказа Twitch по каналам (см. dropBar). Пишется
	// при отказе, стирается успешной отправкой в канал, кнопкой «×» и
	// forget. Только из UI-потока.
	drops map[string]string

	// replyTo — сообщение, на которое отвечаем следующей отправкой, из
	// контекстного меню chatView ("Ответить"). nil — обычная отправка.
	// Сбрасывается после отправки, явной отмены баннера и при
	// переключении на другой канал (см. showChannel) — reply на чужой
	// канал был бы невалидным запросом к Twitch, а не просто путаницей.
	replyTo *chatLine

	// chatters — по каждому каналу (по ID) те, кто уже успел написать
	// хотя бы одно сообщение за эту сессию (по ID автора, чтобы не
	// плодить дубликатов при смене регистра или ника). Источник для
	// автодополнения "@..." (см. onInputTextChanged/matchChatters) —
	// не настоящий список зрителей канала (Twitch отдаёт его только
	// модератору/вещателю через отдельный scope, см. историю
	// обсуждения), а те, кого мы САМИ уже видели говорящими. Копится с
	// нуля на каждый запуск приложения, не персистится. Размер на канал
	// ограничен (maxChattersPerChannel): давно молчавшие вытесняются, иначе
	// в большом чате список рос бы без границы все недели жизни
	// приложения в трее.
	chatters map[string]*domain.ChatterSet

	// mentionPopup — всплывающий список подсказок для "@..." (см.
	// mentionpopup.go). Создаётся один раз в attachMentionPopup, когда
	// уже есть настоящий hwnd главного окна — до этого момента (и если
	// создание почему-то не удалось) nil, и onInputTextChanged просто
	// ничего не показывает, не падая.
	mentionPopup *mentionPopup

	// mentionStart — позиция символа "@" текущего набираемого
	// упоминания в тексте поля ввода (в рунах, не в байтах — см.
	// onInputTextChanged), пока mentionPopup открыт. -1 — упоминание
	// сейчас не набирается. Нужна в commitMention, чтобы знать, что
	// именно (от "@" до курсора) заменить на выбранный вариант.
	mentionStart int

	// mentionAutocomplete — переключатель из настроек (см.
	// domain.Settings.MentionAutocomplete). true по умолчанию
	// (newChatPane) — до входа, пока applySettings ещё не подъехал с
	// настоящим значением, автодополнение ведёт себя так же, как и
	// всегда раньше.
	mentionAutocomplete bool
}

func newChatPane(status statusReporter, fetchIcon ImageFetcher) *chatPane {
	p := &chatPane{
		status:              status,
		fetchIcon:           fetchIcon,
		history:             make(map[string][]chatLine),
		modes:               make(map[string]domain.ChatModes),
		drops:               make(map[string]string),
		watching:            make(map[string]uint64),
		badgeURLs:           make(map[string]map[domain.Badge]string),
		badgeURLsInFlight:   make(pendingSet),
		badgeIcons:          make(map[string]badgeIcon),
		badgeIconsInFlight:  make(pendingSet),
		badgeFailures:       make(map[string]fetchFailure),
		badgeWanted:         make(map[string]bool),
		chatters:            make(map[string]*domain.ChatterSet),
		mentionStart:        -1,
		mentionAutocomplete: true,
	}
	p.view = newChatView(p.startReply, p.openProfile, p.resolveChatBadge)
	return p
}

// attachMentionPopup создаёт попап автодополнения "@..." — после того, как
// declarative-дерево создало главное окно (owner попапа) и поле ввода.
// Попап рисуется тем же шрифтом, что и поле ввода.
func (p *chatPane) attachMentionPopup(owner win.HWND) {
	font := win.HFONT(win.SendMessage(p.input.Handle(), win.WM_GETFONT, 0, 0))
	p.mentionPopup = newMentionPopup(owner, font)

	// Закрываем попап, когда поле ввода теряет клавиатурный фокус —
	// и по клику мимо (на сайдбар/чат внутри того же окна), и по
	// Alt+Tab на другое приложение целиком: WM_KILLFOCUS в обоих
	// случаях реально приходит контролу, который фокус теряет (см.
	// MSDN, "Win32 Activation and Focus" — alt-tab туда включён явно),
	// так что отдельно ловить WM_ACTIVATE владельца не нужно. Сам
	// попап при этом фокус никогда не забирает (SWP_NOACTIVATE/
	// SW_SHOWNOACTIVATE в show — см. popup_mention.go), так что клик
	// по строке в самом попапе этот хендлер не потревожит.
	p.input.FocusedChanged().Attach(func() {
		if !p.input.Focused() {
			p.closeMentionPopup()
		}
	})
}

// setSession подключает chatPane к сессии сразу после успешного входа и
// запускает разовую загрузку глобального каталога бейджей — не откладывая
// до первого сообщения с бейджем: раз он один на всю сессию и понадобится
// почти сразу на любом канале, разумно стартовать загрузку сейчас, а не
// ждать повода (в отличие от каталога КОНКРЕТНОГО канала, см.
// ensureBadgeCatalog — там ожидание оправдано, потому что каналов может
// быть много и не факт, что все будут открыты).
func (p *chatPane) setSession(session *Session) {
	p.session = session

	twitch := session.Twitch
	go func() {
		badges, err := twitch.GlobalBadges()

		p.window.Synchronize(func() {
			if err != nil {
				log.Println("глобальные бейджи:", err)
				return
			}
			p.globalBadges = badges
			// Место под бейджи зарезервировано заранее — достаточно
			// перерисовать.
			p.view.refresh()
		})
	}()
}

// Shutdown останавливает работу UI-части чата перед выходом: события из
// фоновых горутин больше не применяются, попап закрывается. Сами чаты,
// хаб и workspace закрывает composition root после выхода из цикла
// сообщений — здесь сети нет.
func (p *chatPane) Shutdown() {
	p.closed = true
	p.closeMentionPopup()
}

// openProfile открывает окно профиля автора строки (пункт "Профиль
// пользователя" контекстного меню). Иконки бейджей берутся из
// каталога показанного сейчас канала — а именно из него и кликнули по
// сообщению.
func (p *chatPane) openProfile(line chatLine) {
	if p.session == nil || line.AuthorID == "" {
		return
	}

	showProfileDialog(p.window, profileDialogData{
		line:         line,
		resolveBadge: p.resolveFullBadge,
		twitch:       p.session.Twitch,
		fetchImage:   p.fetchIcon,
	})
}

// showChannel показывает накопленную историю канала — иначе после
// переключения на давно не смотренный канал пользователь упирался бы
// в самое начало истории, а не в свежие сообщения (setLines сама
// прокручивает к низу). Сбрасывает незавершённый ответ (баннер
// "Ответить") — reply_parent_message_id привязан к конкретному
// каналу (сообщение оттуда), и отправка такого ответа уже в другой,
// открытый позже канал была бы невалидным запросом к Twitch, а не
// просто путаницей в интерфейсе.
//
// Повторный выбор уже показанного канала (восстановление выделения после
// перестройки списка, см. sidebar.restoreSelection) ничего не сбрасывает.
func (p *chatPane) showChannel(channelID string) {
	if channelID == p.displayedChannelID {
		return
	}
	p.cancelReply()
	p.closeMentionPopup()
	p.displayedChannelID = channelID
	p.view.setLines(p.history[channelID])
	p.updateModeBar()
	p.updateDropBar()
}

// forget вычищает состояние канала, который только что удалили из
// workspace (см. sidebar.onDeleteChannelClicked). history/badgeURLs/
// chatters копились бы годами, если не почистить явно, а видимая
// область — просто продолжила бы показывать текст уже
// несуществующего канала, если это был именно тот, что сейчас открыт.
//
// watching тоже чистим здесь, а не ждём, пока сама watchMessages
// дойдёт до своего Synchronize — иначе между закрытием канала и этим
// моментом есть окно, в которое пользователь может успеть заново
// открыть тот же логин: ensureWatching увидит в watching устаревшую
// запись прежнего читателя и решит, что канал и так уже читается,
// не запустив нового — новый ChatService так и останется непрочитанным.
// Сама прежняя горутина не пострадает от того, что мы стёрли запись
// раньше неё: у неё свой номер поколения (см. watching), и в конце она
// удаляет свою запись только если та ещё совпадает с этим номером —
// если к тому моменту там уже сидит номер нового читателя, она его не
// тронет.
func (p *chatPane) forget(channelID string) {
	delete(p.history, channelID)
	delete(p.badgeURLs, channelID)
	delete(p.chatters, channelID)
	delete(p.watching, channelID)
	delete(p.modes, channelID)
	delete(p.drops, channelID)

	if p.displayedChannelID == channelID {
		p.displayedChannelID = ""
		p.view.setLines(nil)
		p.updateModeBar()
		p.updateDropBar()
	}
}

// ensureWatching запускает постоянного читателя сообщений канала,
// если он ещё не запущен, и заодно (см. ensureBadgeCatalog) убеждается,
// что каталог бейджей канала загружен или уже грузится — вызывать
// нужно для КАЖДОГО открытого канала (см. sidebar.reload), а не только
// при выборе в сайдбаре.
func (p *chatPane) ensureWatching(channel domain.Channel) {
	p.ensureBadgeCatalog(channel)

	if p.watching[channel.ID] != 0 {
		return
	}
	_, service, ok := p.session.Workspace.Get(channel.ID)
	if !ok {
		return
	}

	p.nextWatchGen++
	gen := p.nextWatchGen
	p.watching[channel.ID] = gen
	go p.watchMessages(channel.ID, gen, service)
}

// ensureBadgeCatalog запускает загрузку каталога бейджей канала, если
// его ещё нет в кэше и он прямо сейчас не грузится — тот же приём, что
// sidebar.ensureAvatar для аватарок: сеть в отдельной горутине,
// применение — через Synchronize (см. fetchOnce в asyncfetch.go).
func (p *chatPane) ensureBadgeCatalog(channel domain.Channel) {
	if p.session == nil {
		return
	}
	if _, ok := p.badgeURLs[channel.ID]; ok {
		return
	}

	twitch := p.session.Twitch

	fetchOnce(p.window, p.badgeURLsInFlight, channel.ID,
		fmt.Sprintf("бейджи канала %s:", channel.Name),
		func() (apply func(), err error) {
			catalog, err := twitch.ChannelBadges(channel)
			if err != nil {
				return nil, err
			}

			return func() {
				p.badgeURLs[channel.ID] = catalog
				// Сообщения могли отрисоваться раньше каталога — место под
				// бейджи уже есть, достаточно перерисовать.
				if p.displayedChannelID == channel.ID {
					p.view.refresh()
				}
			}, nil
		})
}

// watchMessages читает сообщения одного канала на всё время его жизни
// (пока Messages() не закроется — уход канала из workspace или
// отзыв/провал ресабскрайба на стороне Hub'а закрывают его сами). Не
// привязан к тому, активен ли канал сейчас — история копится в фоне
// для всех открытых каналов одновременно, иначе сообщения неактивных
// чатов просто некому было бы читать вообще.
//
// Единственная фоновая горутина на канал, читающая ВСЕ потоки сразу
// (обычные сообщения, удаления и режимы чата, см. app.ChatReader) —
// select между каналами, а не отдельные горутины: тот же принцип
// "одна горутина на подписку", что и раньше, просто теперь подписок
// для одного канала физически четыре (см. eventsub.Hub.subscribe), а
// горутина-читатель на стороне UI как была одна, так и осталась.
//
// messages/deletions/modes поочерёдно зануляются при закрытии, а не просто
// помечаются через ok — это не косметика: nil-канал в select блокирует
// именно тот case навсегда (сам select при этом продолжает ждать
// оставшийся живой канал), поэтому обнуление и есть единственный
// способ перестать получать по нему `ok=false` на каждой следующей
// итерации, не проверяя явно два bool'а в условии цикла. Условие
// `messages != nil || deletions != nil || modes != nil` — это и есть
// "жив хотя бы один"; когда все станут nil, оно ложно, и цикл завершается сам, а
// не блокируется навечно (два nil-канала в select с бесконечным
// select{} без этого условия висели бы вечно). На практике все
// закрываются одновременно в Hub.dropChannel, но раздельная проверка не
// помешает, если это когда-нибудь перестанет быть так.
func (p *chatPane) watchMessages(channelID string, gen uint64, service *app.ChatService) {
	messages := service.Messages()
	deletions := service.Deletions()
	modes := service.ChatModes()

	for messages != nil || deletions != nil || modes != nil {
		select {
		case msg, ok := <-messages:
			if !ok {
				messages = nil
				continue
			}
			p.appendMessage(channelID, gen, msg)
		case del, ok := <-deletions:
			if !ok {
				deletions = nil
				continue
			}
			p.deleteMessage(channelID, gen, del.MessageID)
		case m, ok := <-modes:
			if !ok {
				modes = nil
				continue
			}
			p.applyModes(channelID, gen, m)
		}
	}

	p.window.Synchronize(func() {
		// Освобождаем флаг только если он всё ещё "наш" — если канал
		// успели закрыть и заново открыть, пока эта горутина дочитывала
		// закрывающийся канал (см. forget), под этим же ключом уже
		// может сидеть номер поколения НОВОГО читателя, и его трогать
		// нельзя (иначе следующий ensureWatching для этого канала решит,
		// что читателя нет вообще, и запустит третий, лишний).
		if p.watching[channelID] == gen {
			delete(p.watching, channelID)
		}
	})
}

// current — читатель с поколением gen всё ещё актуален для канала. После
// forget (или закрытия и повторного открытия канала) события, накопившиеся
// в очереди Synchronize от прежнего читателя, отбрасываются: иначе они
// заново создали бы history/chatters/modes удалённого канала.
func (p *chatPane) current(channelID string, gen uint64) bool {
	return !p.closed && p.watching[channelID] == gen
}

// applyModes запоминает новые режимы чата канала и, если этот канал
// сейчас показан, обновляет полосу над полем ввода. Вызывается из
// горутины-читателя, поэтому всё — через Synchronize.
func (p *chatPane) applyModes(channelID string, gen uint64, m domain.ChatModes) {
	p.window.Synchronize(func() {
		if !p.current(channelID, gen) {
			return
		}
		p.modes[channelID] = m
		if p.displayedChannelID == channelID {
			p.updateModeBar()
		}
	})
}

// updateModeBar показывает в полосе режимы показанного сейчас канала
// либо прячет её, если ограничений нет. Только из UI-потока.
func (p *chatPane) updateModeBar() {
	labels := p.modes[p.displayedChannelID].Labels()
	if len(labels) == 0 {
		p.modeBar.SetVisible(false)
		return
	}
	p.modeLabel.SetText(labelText(strings.Join(labels, " · ")))
	p.modeBar.SetVisible(true)
}

// dropReasoner — отказ Twitch в отправке: сырые code и message из
// drop_reason (helix.DropError сквозь обёртку app).
type dropReasoner interface {
	DropReason() (code, message string)
}

// dropText — текст плашки отказа: сообщение Twitch, иначе код, иначе
// общая фраза. Длинное обрезается: Label не переносит строки, а его
// минимальная ширина — ширина текста.
func dropText(code, message string) string {
	reason := "отклонено Twitch"
	switch {
	case message != "":
		reason = message
	case code != "":
		reason = code
	}
	return "Сообщение не отправлено: " + domain.TruncateRunes(reason, 70)
}

// setDrop запоминает (text != "") или стирает плашку отказа канала и,
// если он показан, обновляет её. Только из UI-потока.
func (p *chatPane) setDrop(channelID, text string) {
	if p.drops[channelID] == text {
		return
	}
	if text == "" {
		delete(p.drops, channelID)
	} else {
		p.drops[channelID] = text
	}
	if p.displayedChannelID == channelID {
		p.updateDropBar()
	}
}

// updateDropBar показывает плашку отказа показанного канала либо прячет
// её. Высота чата при этом меняется — прилипание к низу держит
// chatView.onResized. Только из UI-потока.
func (p *chatPane) updateDropBar() {
	text := p.drops[p.displayedChannelID]
	if text == "" {
		p.dropBar.SetVisible(false)
		return
	}
	p.dropLabel.SetText(labelText(text))
	p.dropBar.SetVisible(true)
}

func (p *chatPane) onCloseDropClicked() {
	p.setDrop(p.displayedChannelID, "")
}

// deleteMessage помечает сообщение с данным ID как удалённое (см.
// domain.MessageDeletion) — ищет его в уже накопленной истории канала
// и, если этот канал сейчас показан, отражает изменение в chatView.
// Тихо ничего не делает, если сообщение не нашлось — например, его уже
// успели обрезать из истории (historyTrimBatch, см. appendMessage) —
// это не ошибка, просто нечего красить.
func (p *chatPane) deleteMessage(channelID string, gen uint64, messageID string) {
	p.window.Synchronize(func() {
		if !p.current(channelID, gen) {
			return
		}
		lines := p.history[channelID]
		for i := range lines {
			if lines[i].MessageID == messageID {
				lines[i].Deleted = true
				if p.displayedChannelID == channelID {
					p.view.markDeleted(messageID)
				}
				return
			}
		}
	})
}

// appendMessage копит сообщение в истории канала (обрезая её раз в
// historyTrimBatch сообщений — см. константы) и, если этот канал
// сейчас показан, отражает изменение в chatView.
func (p *chatPane) appendMessage(channelID string, gen uint64, msg domain.ChatMessage) {
	// isMentioned — от ОРИГИНАЛЬНОГО текста, до обрезки ведущего
	// "@Автор" ниже: если сообщение отвечает именно viewer'у, этот же
	// "@viewer" в начале — самое настоящее упоминание, и оно не должно
	// пропасть просто из-за того, что мы прячем его из отображаемого
	// текста (см. stripReplyMentionPrefix).
	mentioned := domain.IsMentioned(msg.Text, p.session.Viewer)

	nc := domain.NicknameColor(msg.Author.ID, msg.Author.Login, msg.Author.Color)

	line := chatLine{
		Time:          msg.SentAt,
		TimeText:      formatTimestamp(msg.SentAt),
		Author:        msg.Author.DisplayName,
		AuthorID:      msg.Author.ID,
		AuthorLogin:   msg.Author.Login,
		MessageID:     msg.ID,
		Color:         walk.RGB(nc.R, nc.G, nc.B),
		Text:          domain.StripReplyMentionPrefix(msg.Text, msg.ReplyTo),
		Mentioned:     mentioned,
		Badges:        msg.Badges,
		ReplyTo:       msg.ReplyTo,
		Redemption:    msg.Redemption,
		SystemMessage: msg.SystemMessage,
	}

	p.window.Synchronize(func() {
		if !p.current(channelID, gen) {
			return
		}
		// Всё состояние chatPane (история, chatters, кэши) меняется только
		// в UI-потоке.
		p.trackChatter(channelID, msg.Author)

		lines := append(p.history[channelID], line)
		removed := 0
		if len(lines) > maxHistoryLines+historyTrimBatch {
			removed = len(lines) - maxHistoryLines
			lines = lines[removed:]
		}
		p.history[channelID] = lines

		if p.displayedChannelID != channelID {
			return
		}

		p.view.trimFront(removed)
		p.view.appendLine(line)
	})
}

// trackChatter запоминает автора сообщения как "уже писал в этом
// канале" — источник для автодополнения "@..." (см. matchChatters).
// По ID автора, а не по логину: ID не меняется, даже если человек
// сменит ник, а перезаписывать значение при каждом сообщении всё равно
// дешевле, чем проверять "а не изменилось ли".
func (p *chatPane) trackChatter(channelID string, author domain.User) {
	if author.ID == "" {
		return
	}

	authors, ok := p.chatters[channelID]
	if !ok {
		authors = domain.NewChatterSet(maxChattersPerChannel)
		p.chatters[channelID] = authors
	}
	authors.Add(author)
}

// badgeIcon — иконка бейджа в двух размерах: chat уменьшена до размера
// строки чата один раз при загрузке (без растяжения при каждой
// отрисовке), full — родной размер для окна профиля.
type badgeIcon struct {
	chat, full *walk.Bitmap
}

// resolveChatBadge — коллбэк chatView.paint: иконка для чата, если уже
// загружена. Сеть не трогает: недостающие иконки копятся и грузятся после
// отрисовки (см. requestBadgeIcons).
func (p *chatPane) resolveChatBadge(badge domain.Badge) *walk.Bitmap {
	imageURL := p.badgeImageURL(badge)
	if imageURL == "" {
		return nil
	}
	if icon, ok := p.badgeIcons[imageURL]; ok {
		return icon.chat
	}
	p.requestBadgeIcons(imageURL)
	return nil
}

// resolveFullBadge — иконка в родном размере для окна профиля.
func (p *chatPane) resolveFullBadge(badge domain.Badge) *walk.Bitmap {
	if icon, ok := p.badgeIcons[p.badgeImageURL(badge)]; ok {
		return icon.full
	}
	return nil
}

// requestBadgeIcons запоминает недостающую иконку и один раз ставит в
// очередь UI-потока запуск загрузок — он выполнится уже после текущей
// отрисовки.
func (p *chatPane) requestBadgeIcons(imageURL string) {
	if p.window == nil || p.badgeWanted[imageURL] {
		return
	}
	p.badgeWanted[imageURL] = true
	if p.badgeFetchScheduled {
		return
	}
	p.badgeFetchScheduled = true
	p.window.Synchronize(func() {
		p.badgeFetchScheduled = false
		wanted := p.badgeWanted
		p.badgeWanted = make(map[string]bool)
		for url := range wanted {
			p.ensureBadgeIcon(url)
		}
	})
}

// badgeImageURL ищет URL картинки бейджа: сперва в каталоге показанного
// канала (кастомные уровни подписки, биты), затем в глобальном (модератор,
// Prime и т.п.) — тот же приоритет, что и в вебе Twitch. Каталог берётся
// для displayedChannelID: chatView показывает историю одного канала.
func (p *chatPane) badgeImageURL(badge domain.Badge) string {
	if catalog, ok := p.badgeURLs[p.displayedChannelID]; ok {
		if url, ok := catalog[badge]; ok && url != "" {
			return url
		}
	}
	if url, ok := p.globalBadges[badge]; ok {
		return url
	}
	return ""
}

// ensureBadgeIcon загружает иконку бейджа по URL, если её ещё нет, она не
// грузится прямо сейчас и не провалилась недавно. Кэш общий на все
// каналы.
func (p *chatPane) ensureBadgeIcon(imageURL string) {
	if p.fetchIcon == nil || p.closed {
		return
	}
	if _, ok := p.badgeIcons[imageURL]; ok {
		return
	}
	if f, failed := p.badgeFailures[imageURL]; failed && time.Now().Before(f.retryAt) {
		return
	}

	chatPx := chatBadgePx()
	fetchOnce(p.window, p.badgeIconsInFlight, imageURL, "иконка бейджа:",
		func() (apply func(), err error) {
			img, err := p.fetchIcon(imageURL)
			if err != nil {
				p.window.Synchronize(func() {
					p.badgeFailures[imageURL] = nextFailure(p.badgeFailures[imageURL], time.Now())
				})
				return nil, err
			}
			small := domain.ResizeNearest(img, chatPx)

			// walk.NewBitmapFromImage — GDI, поэтому в UI-потоке.
			return func() {
				full, err := walk.NewBitmapFromImage(img)
				if err != nil {
					log.Println("иконка бейджа:", err)
					return
				}
				chat, err := walk.NewBitmapFromImage(small)
				if err != nil {
					log.Println("иконка бейджа:", err)
					full.Dispose()
					return
				}
				delete(p.badgeFailures, imageURL)
				p.badgeIcons[imageURL] = badgeIcon{chat: chat, full: full}
				p.view.refresh()
			}, nil
		})
}

// startReply включает режим ответа на сообщение — коллбэк из
// контекстного меню chatView ("Ответить"). Показывает баннер над
// полем ввода и переносит туда фокус, чтобы можно было сразу печатать.
func (p *chatPane) startReply(line chatLine) {
	l := line
	p.replyTo = &l

	p.replyLabel.SetText(labelText(fmt.Sprintf("Ответ %s: %s", line.Author, domain.TruncateRunes(line.Text, 60))))
	p.replyBanner.SetVisible(true)
	p.input.SetFocus()
}

func (p *chatPane) cancelReply() {
	p.replyTo = nil
	p.replyBanner.SetVisible(false)
}

func (p *chatPane) onCancelReplyClicked() {
	p.cancelReply()
}

// onSendClicked/onInputKeyDown — отправка сообщения. Send — тоже
// блокирующий HTTP-вызов к Helix, поэтому тоже в горутине; поле ввода
// очищаем сразу (оптимистично), а при ошибке возвращаем текст обратно
// (см. sendCurrentInput).
func (p *chatPane) onSendClicked() {
	p.sendCurrentInput()
}

// onInputKeyDown обрабатывает Enter (отправка) и, пока открыт попап
// автодополнения "@..." (см. mentionPopup), ↑/↓ (перемещение по
// списку), Enter (вставить выбранное — тогда НЕ отправляет сообщение)
// и Esc (закрыть без вставки). Все эти клавиши в обычном
// однострочном LineEdit сами по себе ничего не делают (кроме Enter,
// который мы уже перехватываем под отправку) — перехват им не мешает.
func (p *chatPane) onInputKeyDown(key walk.Key) {
	if p.mentionPopup != nil && p.mentionPopup.visible() {
		switch key {
		case walk.KeyUp:
			p.mentionPopup.move(-1)
			return
		case walk.KeyDown:
			p.mentionPopup.move(1)
			return
		case walk.KeyReturn:
			p.mentionPopup.commitSelected()
			return
		case walk.KeyEscape:
			p.closeMentionPopup()
			return
		}
	}

	if key == walk.KeyReturn {
		p.sendCurrentInput()
	}
}

// setMentionAutocomplete включает/выключает автодополнение "@..." (см.
// domain.Settings.MentionAutocomplete). При выключении на всякий
// случай закрывает уже открытый попап — иначе он мог бы остаться
// висеть до следующего изменения текста.
func (p *chatPane) setMentionAutocomplete(enabled bool) {
	p.mentionAutocomplete = enabled
	if !enabled {
		p.closeMentionPopup()
	}
}

// onInputTextChanged ищет незакрытое "@..." перед курсором при каждом
// изменении текста поля ввода и показывает/обновляет/закрывает попап
// автодополнения соответственно. Не отслеживает перемещение курсора
// БЕЗ изменения текста (клик мышью, стрелки влево/вправо) — если
// пользователь просто кликнул в другое место строки, уже открытый
// попап может на мгновение остаться привязан к прежней позиции; это
// сознательное упрощение, а не недосмотр — закрывается он всё равно
// при следующем же нажатии клавиши, меняющей текст.
func (p *chatPane) onInputTextChanged() {
	if p.mentionPopup == nil || !p.mentionAutocomplete {
		return
	}

	textStr := p.input.Text()
	text := []rune(textStr)
	caretUTF16, _ := p.input.TextSelection()
	caret := domain.RuneIndexFromUTF16(textStr, caretUTF16)

	token, start, ok := domain.MentionTokenBefore(text, caret)
	if !ok {
		p.closeMentionPopup()
		return
	}

	channel, _, ok := p.session.Workspace.Active()
	if !ok {
		p.closeMentionPopup()
		return
	}

	matches := p.matchChatters(channel, token)
	if len(matches) == 0 {
		p.closeMentionPopup()
		return
	}

	p.mentionStart = start
	p.mentionPopup.show(p.input.Handle(), matches, p.commitMention)
}

// matchChatters отдаёт до maxMentionMatches подходящих под token
// (без учёта регистра, по префиксу логина) вариантов для автодополнения
// "@...". Источник — chatters канала (кто уже писал в этом чате, см.
// trackChatter) плюс сам вещатель канала — его добавляем отдельно,
// поскольку он вполне может ни разу не написать в собственном чате и
// тогда не попал бы в chatters, а упомянуть его всё равно хотят
// (ровно так же ведёт себя веб-версия Twitch).
//
// При ПУСТОМ token (только что напечатали "@", ничего после) вещатель
// идёт первым — опять же как в вебе. При непустом — обычная
// алфавитная сортировка по логину, без искусственного приоритета: раз
// пользователь уже что-то печатает, кого показывать первым решает
// совпадение, а не то, кто из них вещатель.
func (p *chatPane) matchChatters(channel domain.Channel, token string) []domain.User {
	broadcaster := domain.User{ID: channel.ID, Login: channel.Name, DisplayName: channel.DisplayName}

	candidates := map[string]domain.User{broadcaster.ID: broadcaster}
	if authors := p.chatters[channel.ID]; authors != nil {
		authors.Each(func(u domain.User) { candidates[u.ID] = u })
	}

	token = strings.ToLower(token)

	var matches []domain.User
	for _, u := range candidates {
		if strings.HasPrefix(strings.ToLower(u.Login), token) {
			matches = append(matches, u)
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if token == "" {
			// Вещатель — первый, остальные — по алфавиту после него.
			iBroadcaster := matches[i].ID == broadcaster.ID
			jBroadcaster := matches[j].ID == broadcaster.ID
			if iBroadcaster != jBroadcaster {
				return iBroadcaster
			}
		}
		return strings.ToLower(matches[i].Login) < strings.ToLower(matches[j].Login)
	})

	const maxMentionMatches = 8
	if len(matches) > maxMentionMatches {
		matches = matches[:maxMentionMatches]
	}

	return matches
}

// commitMention заменяет "@token" (от mentionStart до текущего курсора)
// на "@Логин " выбранного пользователя и закрывает попап. Логин, а не
// отображаемое имя — так оформляет упоминания сам Twitch, и это же
// сравнивает isMentioned.
func (p *chatPane) commitMention(user domain.User) {
	textStr := p.input.Text()
	text := []rune(textStr)
	caretUTF16, _ := p.input.TextSelection()
	caret := domain.RuneIndexFromUTF16(textStr, caretUTF16)

	if p.mentionStart < 0 || p.mentionStart > len(text) || caret > len(text) || caret < p.mentionStart {
		p.closeMentionPopup()
		return
	}

	replacement := []rune("@" + user.Login + " ")

	newText := make([]rune, 0, len(text)-(caret-p.mentionStart)+len(replacement))
	newText = append(newText, text[:p.mentionStart]...)
	newText = append(newText, replacement...)
	newText = append(newText, text[caret:]...)
	newCaretRune := p.mentionStart + len(replacement)

	newTextStr := string(newText)
	// SetTextSelection — сырой EM_SETSEL, ждёт позицию в UTF-16 code
	// units, а newCaretRune посчитан в рунах (см. domain.RuneIndexFromUTF16
	// выше — тот же случай, только в обратную сторону). Переводим уже по
	// НОВОМУ тексту, а не по старому — позиции до и после подстановки в
	// общем случае не совпадают.
	newCaretUTF16 := domain.UTF16IndexFromRune(newTextStr, newCaretRune)

	p.closeMentionPopup()
	p.input.SetText(newTextStr)
	p.input.SetTextSelection(newCaretUTF16, newCaretUTF16)
	p.input.SetFocus()
}

// closeMentionPopup прячет попап и сбрасывает mentionStart — безопасно
// вызывать в любой момент, даже если попап и так уже закрыт.
func (p *chatPane) closeMentionPopup() {
	if p.mentionPopup != nil {
		p.mentionPopup.hide()
	}
	p.mentionStart = -1
}

func (p *chatPane) sendCurrentInput() {
	text := strings.TrimSpace(p.input.Text())
	if text == "" {
		return
	}

	channel, service, ok := p.session.Workspace.Active()
	if !ok {
		p.status.logAndShowError(fmt.Errorf("нет активного чата"))
		return
	}

	var replyToMessageID string
	// originalReplyTo — на случай отказа (см. ниже): нужно не только
	// ID для запроса, но и вся строка целиком, чтобы вернуть баннер
	// "Ответ Автору: ..." ровно таким же, каким он был до отправки.
	var originalReplyTo *chatLine
	if p.replyTo != nil {
		replyToMessageID = p.replyTo.MessageID
		l := *p.replyTo
		originalReplyTo = &l
	}

	p.closeMentionPopup()
	p.input.SetText("")
	p.cancelReply()

	go func() {
		err := service.Send(text, replyToMessageID)

		p.window.Synchronize(func() {
			if p.closed {
				return
			}
			if err == nil {
				p.setDrop(channel.ID, "")
				return
			}

			// Отказ Twitch — плашкой над полем ввода, сырые поля в журнал;
			// прочие ошибки — как раньше, в статус-бар.
			if d, ok := err.(dropReasoner); ok {
				code, message := d.DropReason()
				log.Printf("отправка в %s отклонена Twitch: code=%q message=%q", channel.Name, code, message)
				// Канал могли успеть удалить (forget) — тогда плашку не храним.
				if p.watching[channel.ID] != 0 {
					p.setDrop(channel.ID, dropText(code, message))
				}
			} else {
				p.status.logAndShowError(err)
			}

			// Twitch мог отклонить отправку уже ПОСЛЕ того, как мы
			// оптимистично очистили поле и баннер ответа (бан, таймаут,
			// режим для подписчиков, AutoMod и т.п. — см.
			// helix.Client.Send) — заставлять печатать всё заново было бы
			// недружелюбно. Восстанавливаем, только если поле всё ещё
			// пустое: если пользователь уже начал печатать что-то новое,
			// пока ответ летел туда-обратно, затирать это не нужно.
			if p.input.Text() != "" {
				return
			}

			p.input.SetText(text)
			// SetTextSelection ждёт позицию в UTF-16 code units, а не в
			// рунах: с эмодзи в тексте они различаются.
			end := domain.UTF16IndexFromRune(text, len([]rune(text)))
			p.input.SetTextSelection(end, end)

			// Ответ — только в тот же канал (см. showChannel).
			if originalReplyTo != nil && p.displayedChannelID == channel.ID {
				p.startReply(*originalReplyTo)
			}
		})
	}()
}
