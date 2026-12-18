package store

import (
	"encoding/json"
	"errors"
	"io/ioutil"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
	"twixp/internal/infra/atomicfile"
)

// Store — единственное окно для всего, что приложение сохраняет между
// запусками: настройки, OAuth-токен, список открытых чатов, а в
// будущем — участники каждого чата, история сообщений и что угодно
// ещё. Весь остальной код обращается только к методам Store и никогда
// не трогает файлы на диске напрямую — это единственный пакет, который
// знает про физическую разметку директории данных.
//
// Разметка директории (см. appdir.Dir — %APPDATA%\TwiXP):
//
//	state.json — настройки и список каналов. Не секрет, поэтому
//	             обычный читаемый JSON: его можно и посмотреть, и
//	             поправить руками.
//	token.bin  — OAuth-токен (access + refresh), зашифрованный
//	             Windows DPAPI под текущего пользователя. Единственное
//	             по-настоящему секретное, что мы храним: refresh-токен
//	             даёт доступ к аккаунту надолго, поэтому в открытом
//	             виде на диске он не лежит.
//
// Более тяжёлые данные (история сообщений по каждому каналу,
// потенциально большая и растущая) НЕ должны попадать в state.json —
// когда до них дойдёт очередь, им место в отдельных файлах внутри
// этой же директории, подгружаемых по требованию. Именно поэтому Store
// работает с директорией (Dir), а не с одним файлом.
type Store struct {
	dir string

	mu    sync.Mutex
	state state
	token *domain.Token

	// plaintextLeft — после загрузки в state.json всё ещё лежит токен в
	// открытом виде (не удалось зашифровать или перезаписать файл).
	// Пока флаг стоит, старый источник миграции не удаляется.
	plaintextLeft bool

	// legacySource — старый state.json (источник миграции), который
	// пришлось оставить на месте, потому что токен из него не удалось
	// перенести. В нём лежит открытый токен, поэтому ClearToken удаляет
	// и его: после выхода токена не должно остаться нигде.
	legacySource string
}

// state — то, что реально лежит в state.json.
type state struct {
	// Token — ТОЛЬКО для чтения старых файлов: до появления token.bin
	// токен хранился здесь открытым текстом. Новые версии его сюда
	// никогда не пишут; найденный при загрузке токен переезжает в
	// token.bin, а поле обнуляется (см. adoptLegacyTokenLocked).
	Token    *domain.Token    `json:"token,omitempty"`
	Channels []domain.Channel `json:"channels,omitempty"`
	Settings *domain.Settings `json:"settings,omitempty"`
}

// tokenMagic — первые байты token.bin: версия формата. Даёт возможность
// однажды сменить схему шифрования и отличить старые файлы от новых.
var tokenMagic = []byte("TXP1")

// protectFn/unprotectFn — шифрование токена. В работе это DPAPI
// (см. dpapi_win.go); переменные, а не прямые вызовы, лишь затем,
// чтобы тесты могли подставить простой обратимый "шифр" и проверить
// остальную логику (миграцию, атомарность, обработку сбоев) на любой
// платформе, не завися от Windows.
var (
	protectFn   = protect
	unprotectFn = unprotect
)

// staleTempAge — временные файлы atomicfile старше этого возраста при
// открытии Store считаются остатками прерванной записи и удаляются.
const staleTempAge = time.Minute

// tokenEntropy — дополнительная "соль" для DPAPI, привязывающая блоб к
// нашему приложению: другая программа того же пользователя не
// расшифрует его простым вызовом CryptUnprotectData без знания этой
// константы. Это не криптографический секрет (она есть в бинарнике), а
// разделение по приложениям.
var tokenEntropy = []byte("TwiXP/token/v1")

// NewInMemory создаёт Store без файлов на диске: всё хранится только в
// памяти процесса и пропадает при выходе. Запасной вариант на случай, когда
// каталог данных недоступен (нет прав, нет места): приложение остаётся
// рабочим, просто не помнит токен и настройки между запусками (см.
// Persistent).
func NewInMemory() *Store { return &Store{} }

// Persistent сообщает, пишет ли Store на диск (false — хранилище в памяти).
func (s *Store) Persistent() bool { return s.dir != "" }

// New создаёт Store поверх директории dir (создаётся при первом
// сохранении, если ещё не существует) и сразу читает существующие
// данные. Отсутствие файлов — не ошибка, нормальный случай для первого
// запуска.
//
// legacyDirs — каталоги, где старые версии хранили данные (data рядом с
// exe). Если в dir ещё нет ни state.json, ни token.bin, а в одном из
// legacyDirs есть старый state.json — выполняется одноразовая
// миграция: файл копируется в dir, токен из него уходит в
// зашифрованный token.bin, а старый файл с открытым токеном
// удаляется. Миграция никогда не перезаписывает существующие данные
// в dir.
//
// Повреждённый state.json (например, после обрыва питания на FAT32, где
// замена файла не атомарна) не ошибка: он откладывается в
// state.json.bad, а Store начинает с пустых настроек и списка каналов —
// токен из token.bin при этом читается как обычно. Ошибкой считается
// только невозможность прочитать каталог данных вообще.
func New(dir string, legacyDirs ...string) (*Store, error) {
	s := &Store{dir: dir}

	atomicfile.RemoveStale(s.statePath(), staleTempAge)
	atomicfile.RemoveStale(s.tokenPath(), staleTempAge)

	migratedFrom := s.importLegacy(legacyDirs)

	if err := s.load(); err != nil {
		return nil, err
	}

	if migratedFrom != "" {
		if s.plaintextLeft {
			log.Printf("миграция: токен в %s остался в открытом виде, старый файл не удалён", migratedFrom)
			s.legacySource = migratedFrom
		} else if err := os.Remove(migratedFrom); err != nil {
			log.Printf("миграция: удалить старый %s: %v", migratedFrom, err)
		} else {
			log.Printf("миграция: данные перенесены из %s в %s", migratedFrom, dir)
			// Пустой каталог убираем за собой; если в нём ещё что-то
			// лежит (например, старый лог) — Remove просто откажет.
			os.Remove(filepath.Dir(migratedFrom))
		}
	}

	return s, nil
}

func (s *Store) statePath() string { return filepath.Join(s.dir, "state.json") }
func (s *Store) tokenPath() string { return filepath.Join(s.dir, "token.bin") }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// importLegacy копирует старый state.json в новый каталог, если
// миграция нужна (см. New). Возвращает путь к скопированному
// источнику либо "" — если мигрировать нечего или не получилось
// (тогда просто стартуем с пустого состояния, ошибка уходит в лог).
func (s *Store) importLegacy(legacyDirs []string) string {
	if exists(s.statePath()) || exists(s.tokenPath()) {
		return ""
	}

	for _, ld := range legacyDirs {
		if sameDir(ld, s.dir) {
			continue
		}

		src := filepath.Join(ld, "state.json")
		data, err := ioutil.ReadFile(src)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("миграция: прочитать %s: %v", src, err)
			}
			continue
		}

		if err := os.MkdirAll(s.dir, 0700); err != nil {
			log.Printf("миграция: создать %s: %v", s.dir, err)
			return ""
		}
		if err := atomicfile.Write(s.statePath(), data); err != nil {
			log.Printf("миграция: записать %s: %v", s.statePath(), err)
			return ""
		}
		return src
	}
	return ""
}

func sameDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

func (s *Store) load() error {
	data, err := ioutil.ReadFile(s.statePath())
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.state); err != nil {
			// Unmarshal мог успеть заполнить часть полей — начинаем с
			// чистого листа, а не с половины битого файла.
			s.state = state{}
			s.quarantineState(err)
		}
	case !os.IsNotExist(err):
		return err
	}

	s.token = s.readTokenFile()

	if s.state.Token != nil {
		s.mu.Lock()
		if err := s.adoptLegacyTokenLocked(); err != nil {
			log.Println("перенести токен из state.json в token.bin:", err)
			s.plaintextLeft = true
		}
		s.mu.Unlock()
	}

	return nil
}

// quarantineState откладывает нечитаемый state.json в state.json.bad
// (предыдущий .bad замещается), чтобы его можно было посмотреть руками,
// а следующая запись создала файл заново. Если переименовать не вышло —
// удаляем; не вышло и это — не страшно: первая же запись настроек или
// каналов перезапишет файл целиком.
func (s *Store) quarantineState(cause error) {
	bad := s.statePath() + ".bad"
	os.Remove(bad)
	if err := os.Rename(s.statePath(), bad); err == nil {
		log.Printf("state.json повреждён (%v), отложен в %s; настройки и каналы сброшены", cause, filepath.Base(bad))
		return
	}
	if err := os.Remove(s.statePath()); err == nil {
		log.Printf("state.json повреждён (%v) и удалён; настройки и каналы сброшены", cause)
		return
	}
	log.Printf("state.json повреждён (%v); будет перезаписан при следующем сохранении", cause)
}

// readTokenFile читает и расшифровывает token.bin. Любой сбой (нет
// файла, повреждён, расшифровать нельзя — например, сменили пароль
// учётной записи админом или файл скопирован с другой машины) означает
// просто "токена нет": приложение попросит войти заново, что и есть
// правильная реакция. Ошибка, кроме "нет файла", уходит в лог.
func (s *Store) readTokenFile() *domain.Token {
	raw, err := ioutil.ReadFile(s.tokenPath())
	if err != nil {
		if !os.IsNotExist(err) {
			log.Println("прочитать token.bin:", err)
		}
		return nil
	}

	if len(raw) < len(tokenMagic) || string(raw[:len(tokenMagic)]) != string(tokenMagic) {
		log.Println("token.bin: неизвестный формат, токен проигнорирован")
		return nil
	}

	plain, err := unprotectFn(raw[len(tokenMagic):], tokenEntropy)
	if err != nil {
		log.Println("token.bin: не удалось расшифровать, потребуется новый вход:", err)
		return nil
	}

	var token domain.Token
	err = json.Unmarshal(plain, &token)
	wipe(plain)
	if err != nil {
		log.Println("token.bin: повреждённое содержимое:", err)
		return nil
	}
	return &token
}

// adoptLegacyTokenLocked переносит токен, найденный в state.json в
// открытом виде (старый формат), в token.bin и перезаписывает
// state.json уже без него. Порядок важен: сначала гарантированно
// сохраняем зашифрованную копию, и только потом стираем открытую —
// иначе сбой посередине потерял бы токен.
func (s *Store) adoptLegacyTokenLocked() error {
	legacy := s.state.Token

	if s.token == nil {
		s.token = legacy
		if err := s.saveTokenLocked(); err != nil {
			// Шифрование не удалось — токен остаётся в памяти (сеанс
			// работает), а файл со старым содержимым не трогаем.
			s.state.Token = legacy
			return err
		}
	}

	s.state.Token = nil
	if err := s.saveStateLocked(); err != nil {
		s.state.Token = legacy
		return err
	}
	return nil
}

// saveStateLocked пишет state.json целиком. Вызывающий код должен уже
// держать s.mu — сам лок не берёт.
func (s *Store) saveStateLocked() error {
	if !s.Persistent() {
		return nil
	}

	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}

	return atomicfile.Write(s.statePath(), data)
}

// saveTokenLocked шифрует s.token через DPAPI и пишет token.bin.
// Вызывающий код должен уже держать s.mu.
func (s *Store) saveTokenLocked() error {
	if s.token == nil {
		return errors.New("нечего сохранять: токена нет")
	}
	if !s.Persistent() {
		return nil
	}

	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}

	plain, err := json.Marshal(s.token)
	if err != nil {
		return err
	}

	blob, err := protectFn(plain, tokenEntropy)
	wipe(plain)
	if err != nil {
		return err
	}

	return atomicfile.Write(s.tokenPath(), append(append([]byte{}, tokenMagic...), blob...))
}

// wipe затирает нулями буфер с открытым токеном, чтобы копия секрета не
// дожидалась сборщика мусора в памяти процесса.
func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// ---------------------------------------------------------------
// Токен — под капотом для app.TokenStore (см. адаптер ниже)
// ---------------------------------------------------------------

// LoadToken возвращает сохранённый токен либо app.ErrNoToken, если
// токена ещё нет.
func (s *Store) LoadToken() (domain.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.token == nil {
		return domain.Token{}, app.ErrNoToken
	}
	return *s.token, nil
}

// SaveToken сохраняет токен в зашифрованном виде. Если шифрование или
// запись не удались, токен всё равно остаётся в памяти на время сеанса
// (см. комментарий в AuthService.EnsureAuthenticated), а ошибка
// возвращается вызывающему.
//
// Если в state.json ещё лежит открытый токен от неудавшейся миграции,
// после успешной записи token.bin он оттуда убирается: новый токен уже
// в надёжном месте, а старый открытый только мешает.
func (s *Store) SaveToken(token domain.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.token = &token
	if err := s.saveTokenLocked(); err != nil {
		return err
	}

	if s.state.Token != nil {
		s.state.Token = nil
		if err := s.saveStateLocked(); err != nil {
			log.Println("убрать открытый токен из state.json:", err)
			return nil
		}
		s.plaintextLeft = false
	}
	return nil
}

// ClearToken удаляет сохранённый токен — из памяти, из token.bin и
// открытую копию, оставшуюся от неудавшейся миграции (в state.json и в
// старом каталоге данных). Иначе выход не был бы выходом: после
// перезапуска токен прочитался бы снова.
func (s *Store) ClearToken() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.token = nil
	hadPlaintext := s.state.Token != nil
	s.state.Token = nil
	if !s.Persistent() {
		return nil
	}

	var firstErr error
	if err := os.Remove(s.tokenPath()); err != nil && !os.IsNotExist(err) {
		firstErr = err
	}
	if hadPlaintext {
		if err := s.saveStateLocked(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.legacySource != "" {
		if err := os.Remove(s.legacySource); err != nil && !os.IsNotExist(err) {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			s.legacySource = ""
		}
	}
	if firstErr == nil {
		s.plaintextLeft = false
	}
	return firstErr
}

// ---------------------------------------------------------------
// Список чатов — под капотом для app.ChannelStore (см. адаптер ниже)
// ---------------------------------------------------------------

// LoadChannels возвращает сохранённый список каналов.
func (s *Store) LoadChannels() ([]domain.Channel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	channels := make([]domain.Channel, len(s.state.Channels))
	copy(channels, s.state.Channels)
	return channels, nil
}

// SaveChannels сохраняет список каналов целиком. Срез копируется:
// вызывающий код вправе менять свой срез после вызова.
func (s *Store) SaveChannels(channels []domain.Channel) error {
	saved := make([]domain.Channel, len(channels))
	copy(saved, channels)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.state.Channels = saved
	return s.saveStateLocked()
}

// ---------------------------------------------------------------
// Настройки
// ---------------------------------------------------------------

// LoadSettings возвращает сохранённые настройки, а если их ещё нет
// (первый запуск, или state.json от версии до появления страницы
// настроек) — domain.DefaultSettings(). В отличие от LoadToken это не
// ошибка ни в каком смысле, поэтому и сигнатура без error.
func (s *Store) LoadSettings() domain.Settings {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.state.Settings == nil {
		return domain.DefaultSettings()
	}
	return *s.state.Settings
}

// SaveSettings сохраняет настройки целиком (не по одному полю —
// вызывающий код, см. ui.settingsDialog, уже держит актуальный
// domain.Settings и передаёт его целиком при каждом изменении любого
// переключателя).
func (s *Store) SaveSettings(settings domain.Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.state.Settings = &settings
	return s.saveStateLocked()
}

// ---------------------------------------------------------------
// Адаптеры под узкие интерфейсы app
// ---------------------------------------------------------------
//
// app.TokenStore и app.ChannelStore оба называют свои методы
// Load/Save — один тип в Go не может иметь два метода с одинаковым
// именем и разной сигнатурой. Поэтому Store сам называет методы
// уникально (LoadToken/LoadChannels и т.д.), а под каждый интерфейс
// app отдаётся тонкий адаптер-обёртка. AuthService и ChatWorkspace
// продолжают зависеть от узких интерфейсов и знать не знают, что за
// ними стоит один и тот же файл — это деталь infra.

// AsTokenStore отдаёт app.TokenStore поверх этого Store.
func (s *Store) AsTokenStore() app.TokenStore {
	return tokenAdapter{s}
}

// AsChannelStore отдаёт app.ChannelStore поверх этого же Store.
func (s *Store) AsChannelStore() app.ChannelStore {
	return channelAdapter{s}
}

type tokenAdapter struct{ store *Store }

func (a tokenAdapter) Load() (domain.Token, error) { return a.store.LoadToken() }
func (a tokenAdapter) Save(t domain.Token) error   { return a.store.SaveToken(t) }
func (a tokenAdapter) Clear() error                { return a.store.ClearToken() }

type channelAdapter struct{ store *Store }

func (a channelAdapter) Load() ([]domain.Channel, error) { return a.store.LoadChannels() }
func (a channelAdapter) Save(channels []domain.Channel) error {
	return a.store.SaveChannels(channels)
}

// Компиляционные проверки: адаптеры действительно реализуют то, что
// от них ожидает app.
var _ app.TokenStore = tokenAdapter{}
var _ app.ChannelStore = channelAdapter{}
