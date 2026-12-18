package app

import (
	"errors"
	"fmt"
	"log"
	"runtime/debug"
)

// ErrNotOpen — канала нет среди открытых (и среди ожидающих повторного
// открытия, см. ChatWorkspace.Held). Возвращается как есть, без обёртки,
// поэтому проверяется сравнением: err == app.ErrNotOpen.
var ErrNotOpen = errors.New("канал не открыт")

// ErrWorkspaceClosed — ChatWorkspace уже закрыт (приложение выходит):
// новые чаты не открываются.
var ErrWorkspaceClosed = errors.New("чаты уже закрыты")

// temporaryError — ошибка, которая знает, временная ли она. Так её
// помечает транспорт (ChatReader.Connect): таймаут, обрыв, 5xx, 429 —
// временные, а «канала нет», «нет прав» — постоянные. app не знает
// конкретных типов инфраструктуры и проверяет только этот признак.
type temporaryError interface {
	Temporary() bool
}

// isTemporary — помечена ли ошибка как временная. Ошибка без признака
// считается постоянной.
func isTemporary(err error) bool {
	t, ok := err.(temporaryError)
	return ok && t.Temporary()
}

// authRequiredError — ошибка, которая знает, что дело в авторизации:
// Twitch не принимает токен (отозван или протух refresh-токен). Повтор с
// тем же токеном не поможет, но и канал тут ни при чём — вычёркивать его
// из списка нельзя.
type authRequiredError interface {
	AuthRequired() bool
}

// isAuthRequired — помечена ли ошибка как «нужна повторная авторизация».
func isAuthRequired(err error) bool {
	a, ok := err.(authRequiredError)
	return ok && a.AuthRequired()
}

// wrappedError — ошибка с контекстом, которая не теряет признаки
// временности и авторизации исходной (fmt.Errorf с %v его бы потерял, а %w в Go 1.10
// нет).
type wrappedError struct {
	msg   string
	cause error
}

func (e *wrappedError) Error() string   { return e.msg + ": " + e.cause.Error() }
func (e *wrappedError) Temporary() bool { return isTemporary(e.cause) }

// AuthRequired — как у исходной ошибки.
func (e *wrappedError) AuthRequired() bool { return isAuthRequired(e.cause) }

// wrapError добавляет к ошибке контекст, сохраняя Temporary() и
// AuthRequired().
func wrapError(err error, format string, args ...interface{}) error {
	return &wrappedError{msg: fmt.Sprintf(format, args...), cause: err}
}

// logPanic — для defer в фоновых горутинах app: паника не роняет процесс
// молча (у GUI-сборки нет stderr), а попадает в журнал со стеком. Вызов
// именно в виде `defer logPanic("…")`: recover работает только в функции,
// которую вызвал сам defer.
func logPanic(what string) {
	if r := recover(); r != nil {
		log.Printf("паника в фоновой задаче %q: %v\n%s", what, r, debug.Stack())
	}
}
