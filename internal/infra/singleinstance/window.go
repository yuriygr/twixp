//go:build windows
// +build windows

package singleinstance

import (
	"fmt"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// Вызовы напрямую через syscall: ни lxn/win, ни golang.org/x/sys на
// пиненных коммитах не нужны.
var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")

	procCreateMutex        = kernel32.NewProc("CreateMutexW")
	procCreateEvent        = kernel32.NewProc("CreateEventW")
	procSetEvent           = kernel32.NewProc("SetEvent")
	procAllowSetForeground = user32.NewProc("AllowSetForegroundWindow")
)

const (
	// errorAlreadyExists — GetLastError после CreateMutex/CreateEvent,
	// если объект с таким именем уже существует (вызов при этом успешен и
	// возвращает дескриптор существующего объекта).
	errorAlreadyExists = syscall.Errno(183)

	// asfwAny — AllowSetForegroundWindow(ASFW_ANY): разрешить ЛЮБОМУ
	// процессу выводить своё окно на передний план.
	asfwAny = 0xFFFFFFFF
)

// Guard — то, что держит первый экземпляр: мьютекс "я первый" и событие, на
// которое будят при повторном запуске. Методы безопасны для вызова на nil
// (так выглядит сбой Acquire, при котором приложение всё равно работает).
type Guard struct {
	mutex   syscall.Handle
	event   syscall.Handle
	closing int32 // 1 после Close, читается из горутины ожидания
}

// Acquire пытается стать единственным экземпляром. key — по нему строятся
// имена объектов (на практике каталог данных, см. objectNames).
//
//   - first == true: мы первые. Guard нужно держать до выхода из программы,
//     а на повторные запуски подписаться через OnSecondLaunch.
//   - first == false: другой экземпляр уже работает. Он уже разбужен
//     (получил сигнал показать окно), вызывающему остаётся завершиться.
//   - err != nil: определить не удалось. Тогда first == true и guard == nil:
//     лучше запустить приложение, чем отказать из-за сбоя самой защиты.
func Acquire(key string) (g *Guard, first bool, err error) {
	mutexName, eventName := objectNames(key)

	mutex, exists, err := createMutex(mutexName)
	if err != nil {
		return nil, true, fmt.Errorf("мьютекс: %v", err)
	}

	// Событие создаётся (или открывается) в обоих случаях, до проверки
	// "кто первый": если второй экземпляр успел раньше, чем первый дошёл до
	// создания события, сигнал не теряется — событие автосбрасываемое и
	// остаётся взведённым, пока его не заберёт ожидающий.
	//
	event, _, eventErr := createEvent(eventName)

	if exists {
		// Мы второй. Право на передний план отдаём ДО сигнала: только что
		// запущенный пользователем процесс его имеет, а без явной передачи
		// Windows чаще лишь мигает кнопкой в панели задач, не поднимая окно
		// первого экземпляра.
		procAllowSetForeground.Call(asfwAny)

		if eventErr == nil {
			procSetEvent.Call(uintptr(event))
			syscall.CloseHandle(event)
		}
		syscall.CloseHandle(mutex)
		return nil, false, nil
	}

	if eventErr != nil {
		// Без события будить первый экземпляр нечем, но сама защита от
		// второго экземпляра (мьютекс) работает.
		event = 0
	}
	return &Guard{mutex: mutex, event: event}, true, nil
}

// createMutex создаёт (или открывает) именованный мьютекс. exists — объект с
// таким именем уже был: значит, первый экземпляр уже работает.
func createMutex(name string) (h syscall.Handle, exists bool, err error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, false, err
	}

	// CreateMutexW(атрибуты=nil, bInitialOwner=FALSE, имя).
	r, _, callErr := procCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(namePtr)))
	return created(r, callErr)
}

// createEvent создаёт (или открывает) именованное событие с автосбросом.
func createEvent(name string) (h syscall.Handle, exists bool, err error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, false, err
	}

	// CreateEventW(атрибуты=nil, bManualReset=FALSE, bInitialState=FALSE, имя).
	r, _, callErr := procCreateEvent.Call(0, 0, 0, uintptr(unsafe.Pointer(namePtr)))
	return created(r, callErr)
}

// created разбирает результат CreateMutexW/CreateEventW: нулевой дескриптор —
// ошибка, а ERROR_ALREADY_EXISTS при ненулевом — успех, означающий "объект
// уже существовал".
func created(r uintptr, callErr error) (syscall.Handle, bool, error) {
	if r == 0 {
		return 0, false, callErr
	}
	return syscall.Handle(r), callErr == errorAlreadyExists, nil
}

// OnSecondLaunch запускает горутину, которая вызывает f при каждом
// повторном запуске программы. f вызывается НЕ из UI-потока — окно
// трогать через Synchronize.
func (g *Guard) OnSecondLaunch(f func()) {
	if g == nil || g.event == 0 {
		return
	}

	go func() {
		for {
			r, err := syscall.WaitForSingleObject(g.event, syscall.INFINITE)
			if atomic.LoadInt32(&g.closing) != 0 {
				return
			}
			if err != nil || r != syscall.WAIT_OBJECT_0 {
				return
			}
			f()
		}
	}()
}

// Close освобождает мьютекс и будит горутину ожидания, чтобы она вышла.
// Вызывать необязательно: при завершении процесса Windows закрывает все
// его объекты сама, и "застрявшего" мьютекса после падения не бывает.
// Событие не закрываем — им может ещё пользоваться ожидающая горутина.
func (g *Guard) Close() {
	if g == nil {
		return
	}
	atomic.StoreInt32(&g.closing, 1)
	if g.event != 0 {
		procSetEvent.Call(uintptr(g.event))
	}
	if g.mutex != 0 {
		syscall.CloseHandle(g.mutex)
		g.mutex = 0
	}
}
