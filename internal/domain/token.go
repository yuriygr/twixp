package domain

import "time"

// Token — OAuth user access token для обращения к Twitch Helix и EventSub.
type Token struct {
	AccessToken  string
	RefreshToken string
	Scopes       []string
	ExpiresAt    time.Time
}

// TokenExpiryMargin — за сколько до ExpiresAt токен уже считается
// истёкшим. Запрос, начатый за секунду до срока, доходит до Twitch уже
// после него, а часы машины могут отставать; лучше обновить токен чуть
// раньше, чем получить 401 посреди работы.
const TokenExpiryMargin = 60 * time.Second

// Expired сообщает, истёк ли токен (с запасом TokenExpiryMargin).
// Нулевое значение ExpiresAt трактуется как "срок неизвестен" и не
// считается истёкшим — в этом случае источником истины становится
// 401-ответ сервера, а не наше собственное предположение о времени
// жизни токена.
func (t Token) Expired() bool {
	return t.expiredAt(time.Now())
}

func (t Token) expiredAt(now time.Time) bool {
	return !t.ExpiresAt.IsZero() && !now.Add(TokenExpiryMargin).Before(t.ExpiresAt)
}
