package domain

import (
	"reflect"
	"testing"
)

func chatterIDs(s *ChatterSet) []string {
	var ids []string
	s.Each(func(u User) { ids = append(ids, u.ID) })
	return ids
}

func TestChatterSetEvictsLeastRecent(t *testing.T) {
	s := NewChatterSet(3)
	for _, id := range []string{"1", "2", "3"} {
		s.Add(User{ID: id})
	}
	// "1" написал снова — теперь самый давний "2".
	s.Add(User{ID: "1", Login: "новый_ник"})
	s.Add(User{ID: "4"})

	if got, want := chatterIDs(s), []string{"4", "1", "3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("порядок %v, ожидали %v", got, want)
	}
	if s.Len() != 3 {
		t.Fatalf("Len = %d, ожидали 3", s.Len())
	}

	var login string
	s.Each(func(u User) {
		if u.ID == "1" {
			login = u.Login
		}
	})
	if login != "новый_ник" {
		t.Fatalf("повторный Add должен обновить данные автора, ник %q", login)
	}
}

func TestChatterSetIgnoresEmptyIDAndClampsMax(t *testing.T) {
	s := NewChatterSet(0)
	s.Add(User{Login: "без_id"})
	if s.Len() != 0 {
		t.Fatal("автор без ID не должен запоминаться")
	}
	s.Add(User{ID: "1"})
	s.Add(User{ID: "2"})
	if got := chatterIDs(s); !reflect.DeepEqual(got, []string{"2"}) {
		t.Fatalf("при max<1 потолок должен быть 1, а осталось %v", got)
	}
}
