package domain

import (
	"reflect"
	"testing"
)

func TestFormatViewers(t *testing.T) {
	cases := map[int]string{
		0:          "0",
		999:        "999",
		1000:       "1 тыс.",
		1234:       "1,2 тыс.",
		15000:      "15 тыс.",
		999999:     "999,9 тыс.",
		1000000:    "1 млн",
		1500000:    "1,5 млн",
		12345678:   "12,3 млн",
		1000000000: "1000 млн",
	}
	for n, want := range cases {
		if got := formatViewers(n); got != want {
			t.Errorf("formatViewers(%d) = %q, ожидали %q", n, got, want)
		}
	}
}

func TestFollowedChannelLabels(t *testing.T) {
	f := FollowedChannel{Channel: Channel{Name: "login"}}
	if f.Title() != "login" || f.ListLabel() != "login" {
		t.Fatalf("без имени и эфира: %q / %q", f.Title(), f.ListLabel())
	}
	f = FollowedChannel{Channel: Channel{Name: "login", DisplayName: "Имя"}, Live: true, Game: "Игра", Viewers: 1234}
	if got, want := f.ListLabel(), "● Имя — Игра, 1,2 тыс."; got != want {
		t.Fatalf("ListLabel = %q, ожидали %q", got, want)
	}
	f.Game = ""
	if got, want := f.ListLabel(), "● Имя — 1,2 тыс."; got != want {
		t.Fatalf("без игры ListLabel = %q, ожидали %q", got, want)
	}
}

func mergedIDs(list []FollowedChannel) []string {
	ids := make([]string, len(list))
	for i, f := range list {
		ids[i] = f.Channel.ID + ":" + f.Title()
	}
	return ids
}

func TestMergeFollowedOrderAndLive(t *testing.T) {
	followed := []Channel{
		{ID: "1", Name: "bravo"},
		{ID: "2", Name: "Alpha"},
		{ID: "3", Name: "charlie"},
		{ID: "4", Name: "delta"},
	}
	live := []LiveStream{
		{UserID: "3", Game: "Игра", Viewers: 10},
		{UserID: "4", Viewers: 50},
		// Канал из хвоста, обрезанного лимитом страниц.
		{UserID: "9", Login: "echo", DisplayName: "Echo", Viewers: 10},
	}

	got := MergeFollowed(followed, live)
	want := []string{"4:delta", "3:charlie", "9:Echo", "2:Alpha", "1:bravo"}
	if !reflect.DeepEqual(mergedIDs(got), want) {
		t.Fatalf("порядок %v, ожидали %v", mergedIDs(got), want)
	}
	if !got[1].Live || got[1].Game != "Игра" || got[1].Viewers != 10 {
		t.Fatalf("данные трансляции не перенесены: %+v", got[1])
	}
	if got[3].Live {
		t.Fatalf("канал не в эфире помечен как live: %+v", got[3])
	}
}

func TestMergeFollowedCollapsesDuplicateIDs(t *testing.T) {
	followed := []Channel{
		{ID: "1", Name: "a"},
		{ID: "1", Name: "a-дубль"},
		{ID: "", Name: "без_id_1"},
		{ID: "", Name: "без_id_2"},
	}
	live := []LiveStream{
		{UserID: "1", Viewers: 5},
		{UserID: "1", Viewers: 7},
		{UserID: "2", Login: "b", Viewers: 3},
		{UserID: "2", Login: "b", Viewers: 4},
		{UserID: "", Login: "c", Viewers: 1},
	}

	got := MergeFollowed(followed, live)
	want := []string{"1:a", "2:b", ":c", ":без_id_1", ":без_id_2"}
	if !reflect.DeepEqual(mergedIDs(got), want) {
		t.Fatalf("список %v, ожидали %v", mergedIDs(got), want)
	}
	if got[0].Viewers != 5 {
		t.Fatalf("из дубликатов трансляции берётся первая, зрителей %d", got[0].Viewers)
	}
	// Канал без ID не сопоставляется с трансляцией без ID.
	if got[3].Live || got[4].Live {
		t.Fatal("каналы без ID не должны получать чужую трансляцию")
	}
}

func TestFilterFollowed(t *testing.T) {
	list := []FollowedChannel{
		{Channel: Channel{ID: "1", Name: "ivan", DisplayName: "Иван"}},
		{Channel: Channel{ID: "2", Name: "petr", DisplayName: "Пётр"}},
		{Channel: Channel{ID: "3", Name: "ivanova"}},
	}
	got := FilterFollowed(list, " IVAN ", map[string]bool{"3": true})
	if len(got) != 1 || got[0].Channel.ID != "1" {
		t.Fatalf("фильтр по логину: %+v", got)
	}
	got = FilterFollowed(list, "пётр", nil)
	if len(got) != 1 || got[0].Channel.ID != "2" {
		t.Fatalf("фильтр по имени: %+v", got)
	}
	if got = FilterFollowed(list, "", nil); len(got) != 3 {
		t.Fatalf("пустой запрос должен оставлять всё: %+v", got)
	}
}
