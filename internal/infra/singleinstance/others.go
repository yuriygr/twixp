//go:build !windows
// +build !windows

package singleinstance

// Заглушка для не-Windows платформ: приложение целиком работает только под
// Windows, а этот файл нужен, чтобы ядро (domain/app/infra) собиралось и
// проверялось современным Go на любой хост-системе (make vet-core). Здесь
// любой процесс — "первый".

// Guard — см. версию для Windows.
type Guard struct{}

// Acquire всегда считает процесс первым.
func Acquire(key string) (*Guard, bool, error) { return &Guard{}, true, nil }

// OnSecondLaunch ничего не делает.
func (g *Guard) OnSecondLaunch(f func()) {}

// Close ничего не делает.
func (g *Guard) Close() {}
