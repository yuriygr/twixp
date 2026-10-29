package domain

import "container/list"

// ChatterSet — множество тех, кто писал в канале, с потолком размера: когда
// места не хватает, вытесняется тот, кто писал давнее всех (LRU). Нужен
// автодополнению "@ников": список собирается из увиденных сообщений и без
// границы рос бы весь срок жизни приложения (а оно неделями висит в
// трее, и в большом чате за это время набираются десятки тысяч
// уникальных авторов).
//
// Ключ — ID автора, а не ник: ID не меняется, даже если человек сменит
// ник. Не потокобезопасен: пользуются из одного (UI) потока.
type ChatterSet struct {
	max   int
	order *list.List               // от самого свежего (Front) к самому давнему (Back)
	items map[string]*list.Element // ID → элемент order со значением User
}

// NewChatterSet создаёт пустое множество на max человек (минимум 1).
func NewChatterSet(max int) *ChatterSet {
	if max < 1 {
		max = 1
	}
	return &ChatterSet{
		max:   max,
		order: list.New(),
		items: make(map[string]*list.Element),
	}
}

// Add запоминает автора. Уже известного освежает (актуальные ник и цвет
// заменяют прежние) и делает самым свежим; новый при переполнении
// вытесняет самого давнего. Автор без ID игнорируется.
func (s *ChatterSet) Add(u User) {
	if u.ID == "" {
		return
	}

	if el, ok := s.items[u.ID]; ok {
		el.Value = u
		s.order.MoveToFront(el)
		return
	}

	s.items[u.ID] = s.order.PushFront(u)

	if s.order.Len() > s.max {
		oldest := s.order.Back()
		s.order.Remove(oldest)
		delete(s.items, oldest.Value.(User).ID)
	}
}

// Len — сколько человек сейчас помнит множество.
func (s *ChatterSet) Len() int { return s.order.Len() }

// Each вызывает f для каждого запомненного, от самого свежего к самому
// давнему.
func (s *ChatterSet) Each(f func(User)) {
	for el := s.order.Front(); el != nil; el = el.Next() {
		f(el.Value.(User))
	}
}
