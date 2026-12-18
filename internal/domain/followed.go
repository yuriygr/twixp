package domain

import (
	"fmt"
	"sort"
	"strings"
)

// LiveStream — идущая сейчас трансляция канала из подписок (Get
// Followed Streams). Логин и имя дублируют данные канала: если список
// подписок обрезан лимитом страниц, а трансляция канала из хвоста
// всё же пришла, её можно показать, не имея канала в основном списке
// (см. MergeFollowed).
type LiveStream struct {
	UserID      string
	Login       string
	DisplayName string
	Game        string
	Viewers     int
}

// FollowedChannel — канал из подписок пользователя вместе с тем, идёт
// ли сейчас эфир. Нужен списку "Добавить канал": там это справочник, из
// которого выбирают, какой чат открыть.
type FollowedChannel struct {
	// Channel — ID, логин и отображаемое имя; AvatarURL здесь пуст
	// (Get Followed Channels аватарок не отдаёт), его подтягивает уже
	// открытие канала.
	Channel Channel
	Live    bool
	Game    string // пусто, если не в эфире или игра не указана
	Viewers int    // 0, если не в эфире
}

// Title — как называть канал человеку: отображаемое имя, а если его
// нет — логин.
func (f FollowedChannel) Title() string {
	if f.Channel.DisplayName != "" {
		return f.Channel.DisplayName
	}
	return f.Channel.Name
}

// ListLabel — строка в списке: "Имя" для канала не в эфире и
// "● Имя — Игра, 1,2 тыс." для идущей трансляции.
func (f FollowedChannel) ListLabel() string {
	if !f.Live {
		return f.Title()
	}

	details := formatViewers(f.Viewers)
	if f.Game != "" {
		details = f.Game + ", " + details
	}
	return "● " + f.Title() + " — " + details
}

// formatViewers — "123", "1,2 тыс.", "15 тыс.", "1,5 млн": один знак
// после запятой, без хвостового ",0".
func formatViewers(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1000000:
		return formatTenths(n/100, "тыс.") // 1234 → 12 десятых тысячи
	default:
		return formatTenths(n/100000, "млн")
	}
}

// formatTenths — "12 тыс." для tenths=120 и "1,2 тыс." для tenths=12.
func formatTenths(tenths int, unit string) string {
	whole, frac := tenths/10, tenths%10
	if frac == 0 {
		return fmt.Sprintf("%d %s", whole, unit)
	}
	return fmt.Sprintf("%d,%d %s", whole, frac, unit)
}

// MergeFollowed собирает единый список: все каналы из подписок, у тех, чья
// трансляция идёт, — отметка и подробности. Порядок: сначала те, кто в
// эфире (по убыванию зрителей, при равенстве — по имени), затем
// остальные по алфавиту без учёта регистра.
//
// Трансляции каналов, которых нет в followed (список подписок мог
// оборваться на лимите страниц), добавляются тоже — иначе человек не
// увидел бы канал, который прямо сейчас в эфире.
//
// Повторы одного ID (страницы ответа Twitch могут сдвинуться, пока мы их
// листаем) схлопываются: остаётся первое вхождение. Записи без ID не
// схлопываются и ни с чем не сопоставляются — по пустому ключу нельзя
// понять, один это канал или разные.
func MergeFollowed(followed []Channel, live []LiveStream) []FollowedChannel {
	liveByID := make(map[string]LiveStream, len(live))
	for _, s := range live {
		if s.UserID == "" {
			continue
		}
		if _, dup := liveByID[s.UserID]; !dup {
			liveByID[s.UserID] = s
		}
	}

	result := make([]FollowedChannel, 0, len(followed)+len(live))
	seen := make(map[string]bool, len(followed)+len(live))

	for _, ch := range followed {
		if ch.ID != "" {
			if seen[ch.ID] {
				continue
			}
			seen[ch.ID] = true
		}

		item := FollowedChannel{Channel: ch}
		if s, ok := liveByID[ch.ID]; ok {
			item.Live, item.Game, item.Viewers = true, s.Game, s.Viewers
		}
		result = append(result, item)
	}

	for _, s := range live {
		if s.UserID != "" {
			if seen[s.UserID] {
				continue
			}
			seen[s.UserID] = true
		}
		result = append(result, FollowedChannel{
			Channel: Channel{ID: s.UserID, Name: s.Login, DisplayName: s.DisplayName},
			Live:    true,
			Game:    s.Game,
			Viewers: s.Viewers,
		})
	}

	// Ключи сортировки в нижнем регистре считаются один раз на элемент, а
	// не в каждом сравнении.
	sorted := make([]followedSortItem, len(result))
	for i, f := range result {
		sorted[i] = followedSortItem{item: f, key: strings.ToLower(f.Title())}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.item.Live != b.item.Live {
			return a.item.Live
		}
		if a.item.Live && a.item.Viewers != b.item.Viewers {
			return a.item.Viewers > b.item.Viewers
		}
		return a.key < b.key
	})
	for i := range sorted {
		result[i] = sorted[i].item
	}

	return result
}

// followedSortItem — элемент списка вместе с заранее посчитанным ключом
// сортировки по имени.
type followedSortItem struct {
	item FollowedChannel
	key  string
}

// FilterFollowed оставляет в списке каналы, у которых логин или имя
// содержат query (без учёта регистра; пустой query — все), и выбрасывает
// те, чьи ID есть в exclude (уже открытые чаты — их незачем предлагать
// ещё раз). Порядок сохраняется.
func FilterFollowed(list []FollowedChannel, query string, exclude map[string]bool) []FollowedChannel {
	query = strings.ToLower(strings.TrimSpace(query))

	result := make([]FollowedChannel, 0, len(list))
	for _, f := range list {
		if exclude[f.Channel.ID] {
			continue
		}
		if query != "" &&
			!strings.Contains(strings.ToLower(f.Channel.Name), query) &&
			!strings.Contains(strings.ToLower(f.Channel.DisplayName), query) {
			continue
		}
		result = append(result, f)
	}
	return result
}
