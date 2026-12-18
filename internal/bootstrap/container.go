//go:build windows
// +build windows

// Package bootstrap — корень композиции: единственное место, которое знает,
// как из частей собрать работающее приложение, и в каком порядке всё
// создавать и закрывать.
//
// Container хранит то, что живёт весь процесс (журнал, хранилище, кэш
// картинок, авторизация); то, что появляется только после входа в Twitch
// (Helix-клиент, EventSub-хаб, ChatWorkspace), строится методом SignIn (см.
// session.go) и закрывается вместе с контейнером.
//
// Container не раздаёт свои поля: окно видит его только как узкий
// интерфейс ui.Backend (7 методов), а app и ui внутри получают лишь
// порты (app.TwitchAPI, app.SessionEvents и т.п.). Поэтому "достать из
// контейнера" что угодно нельзя, и зависимости видны в сигнатурах.
package bootstrap

import (
	"errors"
	"image"
	"log"
	"path/filepath"
	"sync"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/appdir"
	"twixp/internal/infra/applog"
	"twixp/internal/infra/auth"
	"twixp/internal/infra/imgcache"
	"twixp/internal/infra/nettls"
	"twixp/internal/infra/singleinstance"
	"twixp/internal/infra/store"
	"twixp/internal/lifecycle"
	"twixp/internal/ui"
)

const (
	// maxImageBytes — потолок на размер одной скачиваемой картинки.
	maxImageBytes = 4 << 20
	// imageCacheBytes — сколько места на диске может занимать кэш картинок;
	// сверх этого вытесняются самые давно не использованные.
	imageCacheBytes = 20 << 20
	// profileRefreshInterval — как часто обновлять аватарки и имена
	// открытых каналов, пока приложение работает (после первого обновления
	// сразу при входе). Приложение может неделями висеть в трее, а стример
	// за это время вполне сменит аватарку.
	profileRefreshInterval = 12 * time.Hour
)

// ErrAnotherInstance — приложение уже запущено: второй процесс разбудил
// первый (тот покажет своё окно), и этому остаётся тихо завершиться.
var ErrAnotherInstance = errors.New("уже запущен другой экземпляр приложения")

// Config — то, что нельзя вычислить, а надо задать снаружи: идентификатор
// приложения Twitch и права, которые оно просит при входе.
type Config struct {
	ClientID string
	Scopes   []string
}

// Container — собранная инфраструктура процесса.
type Container struct {
	cfg     Config
	dataDir string

	cleanup lifecycle.Stack

	// signInMu защищает signInBusy/signedIn — защиту от повторного SignIn
	// (см. ErrAlreadySignedIn).
	signInMu   sync.Mutex
	signInBusy bool
	signedIn   bool

	instance *singleinstance.Guard
	store    *store.Store
	auth     *app.AuthService
	images   *imgcache.Cache

	// warning — предупреждение для пользователя о деградации (например,
	// "хранилище в памяти"); пусто, если всё в порядке.
	warning string
}

// Container — то, что окно получает от остального приложения.
var _ ui.Backend = (*Container)(nil)

// New собирает инфраструктуру процесса. Порядок существенен и держится на
// порядке регистрации очистки: что создано раньше, закрывается позже.
//
// Возвращает ErrAnotherInstance, если приложение уже запущено. Любые другие
// сбои не фатальны (окно обязано открыться в любом случае — это
// единственный способ пользователя общаться с приложением): они уходят в
// журнал, а кое-что (например, недоступное хранилище) заменяется запасным
// вариантом с предупреждением (см. StartupWarning).
func New(cfg Config) (*Container, error) {
	c := &Container{
		cfg: cfg,
		// Данные живут в профиле пользователя (%APPDATA%\TwiXP), а не рядом
		// с exe: так они переживают переезд папки с программой, не лежат в
		// каталоге, куда обычному пользователю может быть запрещена запись,
		// и у каждого пользователя машины свои.
		dataDir: appdir.Dir(),
	}

	// Единственный экземпляр: два процесса делят каталог данных (токен,
	// state.json, журнал), и параллельная работа ломает вход (refresh-токен
	// одноразовый). Проверка — самым первым делом, ДО журнала и хранилища:
	// иначе второй экземпляр успел бы ротировать журнал и тронуть данные.
	c.cleanup.OnError = func(name string, err error) {
		log.Printf("завершение: %s: %v", name, err)
	}

	instance, first, instanceErr := singleinstance.Acquire(c.dataDir)
	if !first {
		return nil, ErrAnotherInstance
	}
	c.instance = instance
	c.cleanup.Add("защита от второго экземпляра", func() error { instance.Close(); return nil })

	if f := applog.Open(c.dataDir); f != nil {
		c.cleanup.Add("журнал", f.Close)
	}
	if instanceErr != nil {
		// Журнал открылся только сейчас, поэтому и сообщаем только сейчас.
		log.Println("защита от второго экземпляра не работает:", instanceErr)
	}

	c.store = c.openStore()

	authFlow := auth.NewDeviceFlow(cfg.ClientID, cfg.Scopes)
	c.auth = app.NewAuthService(c.store.AsTokenStore(), authFlow, authFlow)

	// Аватарки и иконки бейджей — обычные публичные CDN-картинки, токен не
	// нужен, поэтому отдельный HTTP-клиент, не завязанный на сессию входа.
	// TLS-конфигурация общая (nettls) — иначе это был бы ещё один
	// потребитель, заново наступающий на грабли с корневыми сертификатами.
	download := imgcache.NewHTTPDownloader(nettls.NewHTTPClient(nettls.DefaultTimeout), maxImageBytes)
	c.images = imgcache.New(filepath.Join(c.dataDir, "cache"), imageCacheBytes, download)

	return c, nil
}

// badgeCacheDir — каталог кэша каталогов бейджей: рядом с картинками, в
// подкаталоге (imgcache подкаталоги не трогает). Пусто, если хранилище
// в памяти, — тогда каталоги бейджей не кэшируются на диске.
func (c *Container) badgeCacheDir() string {
	if !c.store.Persistent() {
		return ""
	}
	return filepath.Join(c.dataDir, "cache", "badges")
}

// openStore открывает файловое хранилище. Старый data рядом с exe
// (appdir.LegacyDirs) — источник одноразовой миграции: store.New сам
// перенесёт оттуда данные, зашифрует токен и удалит старый файл с открытым
// токеном.
//
// Не получилось (нет прав, нет места, повреждён state.json) — работаем с
// хранилищем в памяти: приложение остаётся рабочим, просто токен и
// настройки не переживут перезапуск. Пользователю об этом говорит
// StartupWarning.
func (c *Container) openStore() *store.Store {
	s, err := store.New(c.dataDir, appdir.LegacyDirs()...)
	if err != nil {
		log.Println("открыть хранилище, работаем без сохранения:", err)
		c.warning = "каталог данных недоступен — токен и настройки не сохраняются"
		return store.NewInMemory()
	}
	return s
}

// Close освобождает всё, что открыто в New и в SignIn (сессию чатов), в
// обратном порядке. Вызывать через defer в main. Безопасен до SignIn и
// повторно; сессия, созданная SignIn уже после Close, закрывается сразу же
// (см. lifecycle.Stack.Add).
func (c *Container) Close() error {
	return c.cleanup.Close()
}

// StartupWarning — предупреждение о деградации (пусто, если всё в
// порядке); окно показывает его сразу при старте (см. ui.Backend).
func (c *Container) StartupWarning() string { return c.warning }

// OnSecondLaunch регистрирует действие на повторный запуск exe (см.
// singleinstance); окно использует его, чтобы показать себя.
func (c *Container) OnSecondLaunch(f func()) { c.instance.OnSecondLaunch(f) }

// FetchImage — загрузка картинки по ссылке с дисковым кэшем (см.
// imgcache.Cache.Fetch). Подходит под ui.ImageFetcher.
func (c *Container) FetchImage(url string) (image.Image, error) {
	return c.images.Fetch(url)
}

// LoadSettings отдаёт сохранённые настройки. Подходит для ui.New.
func (c *Container) LoadSettings() domain.Settings {
	return c.store.LoadSettings()
}

// SaveSettings сохраняет настройки. Подходит для ui.New.
func (c *Container) SaveSettings(s domain.Settings) error {
	return c.store.SaveSettings(s)
}
