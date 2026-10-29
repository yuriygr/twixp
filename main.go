//go:build windows
// +build windows

package main

import (
	"log"

	"twixp/internal/bootstrap"
	"twixp/internal/ui"
)

// TwiXP — Twitch-чат клиент для Windows XP. Всё, что касается сборки
// приложения (порядок создания и закрытия, вход, хаб, хранилище), живёт в
// internal/bootstrap; здесь только запуск.
//
// Окно обязано открыться в любом случае — это единственный способ
// пользователя вообще взаимодействовать с приложением. Поэтому ничего здесь
// не паникует и не выходит с os.Exit на ошибках старта: они уходят в
// лог-файл и всплывают в статус-баре уже изнутри ui.MainWindow.
func main() {
	c, err := bootstrap.New(bootstrap.Config{ClientID: clientID, Scopes: scopes})
	if err == bootstrap.ErrAnotherInstance {
		return // первый экземпляр уже разбужен и покажет своё окно
	}
	if err != nil {
		log.Println("запуск:", err)
		return
	}
	// Ошибки очистки Container сам пишет в журнал в момент сбоя (пока он
	// открыт), поэтому итоговую ошибку здесь не разбираем.
	defer c.Close()

	mw, err := ui.New(c)
	if err != nil {
		// Единственное по-настоящему фатальное состояние: если не удалось
		// создать само окно (сбой Windows API), показать пользователю
		// нечего — остаётся только лог.
		log.Println("создать окно:", err)
		return
	}

	go mw.EnsureSignedIn()

	mw.Run()
}
