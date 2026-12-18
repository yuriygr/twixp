package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"twixp/internal/app"
	"twixp/internal/domain"
)

// fakeCrypto подменяет DPAPI обратимым "шифром" (XOR), чтобы логика
// Store проверялась на любой платформе.
func fakeCrypto(t *testing.T) {
	t.Helper()
	rev := func(d, _ []byte) ([]byte, error) {
		out := make([]byte, len(d))
		for i := range d {
			out[i] = d[i] ^ 0x5a
		}
		return out, nil
	}
	protectFn, unprotectFn = rev, rev
	t.Cleanup(func() { protectFn, unprotectFn = protect, unprotect })
}

// brokenCrypto — шифрование недоступно (как DPAPI-заглушка не на Windows).
func brokenCrypto(t *testing.T) {
	t.Helper()
	fail := func(_, _ []byte) ([]byte, error) { return nil, errors.New("DPAPI сломан") }
	protectFn, unprotectFn = fail, fail
	t.Cleanup(func() { protectFn, unprotectFn = protect, unprotect })
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mustNew(t *testing.T, dir string, legacy ...string) *Store {
	t.Helper()
	s, err := New(dir, legacy...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestStubDPAPIRefuses(t *testing.T) {
	if _, err := protect([]byte("x"), nil); err == nil {
		t.Skip("настоящий DPAPI (Windows) — заглушка не проверяется")
	}
	if _, err := unprotect([]byte("x"), nil); err == nil {
		t.Fatal("заглушка unprotect должна отказывать")
	}
}

func TestTokenRoundTrip(t *testing.T) {
	fakeCrypto(t)
	dir := t.TempDir()

	s := mustNew(t, dir)
	if _, err := s.LoadToken(); err != app.ErrNoToken {
		t.Fatalf("пустой Store: %v, ожидали ErrNoToken", err)
	}
	tok := domain.Token{AccessToken: "a", RefreshToken: "r", Scopes: []string{"x"}}
	if err := s.SaveToken(tok); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readFile(t, filepath.Join(dir, "token.bin")), `"r"`) {
		t.Fatal("token.bin не должен содержать токен открытым текстом")
	}

	got, err := mustNew(t, dir).LoadToken()
	if err != nil || got.AccessToken != "a" || got.RefreshToken != "r" {
		t.Fatalf("после перезапуска: %+v, %v", got, err)
	}
}

func TestSaveTokenKeepsTokenInMemoryOnFailure(t *testing.T) {
	brokenCrypto(t)
	s := mustNew(t, t.TempDir())

	if err := s.SaveToken(domain.Token{AccessToken: "new"}); err == nil {
		t.Fatal("ожидали ошибку шифрования")
	}
	got, err := s.LoadToken()
	if err != nil || got.AccessToken != "new" {
		t.Fatalf("контракт TokenStore.Save: токен должен быть в памяти, получили %+v, %v", got, err)
	}
}

func TestUnknownTokenFormatIsNoToken(t *testing.T) {
	fakeCrypto(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "token.bin"), "XXXXgarbage")

	if _, err := mustNew(t, dir).LoadToken(); err != app.ErrNoToken {
		t.Fatalf("ожидали ErrNoToken, получили %v", err)
	}
}

func TestCorruptStateIsQuarantined(t *testing.T) {
	fakeCrypto(t)
	dir := t.TempDir()

	s := mustNew(t, dir)
	if err := s.SaveToken(domain.Token{AccessToken: "a", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	broken := `{"channels": [{"ID":"1"}], "settings": {tru`
	writeFile(t, filepath.Join(dir, "state.json"), broken)

	s2, err := New(dir)
	if err != nil {
		t.Fatalf("битый state.json не должен ронять Store: %v", err)
	}
	if !s2.Persistent() {
		t.Fatal("Store должен остаться дисковым")
	}
	if tok, err := s2.LoadToken(); err != nil || tok.RefreshToken != "r" {
		t.Fatalf("токен из token.bin должен читаться: %+v, %v", tok, err)
	}
	if ch, _ := s2.LoadChannels(); len(ch) != 0 {
		t.Fatalf("каналы из битого файла не должны частично подхватываться: %v", ch)
	}
	if got := readFile(t, filepath.Join(dir, "state.json.bad")); got != broken {
		t.Fatalf("state.json.bad: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("битый state.json должен быть убран с места: %v", err)
	}

	// Сохранение снова работает.
	if err := s2.SaveChannels([]domain.Channel{{ID: "2"}}); err != nil {
		t.Fatal(err)
	}
	ch, _ := mustNew(t, dir).LoadChannels()
	if len(ch) != 1 || ch[0].ID != "2" {
		t.Fatalf("после перезапуска: %v", ch)
	}
}

func TestSaveChannelsCopiesSlice(t *testing.T) {
	s := NewInMemory()
	in := []domain.Channel{{ID: "1"}, {ID: "2"}}
	if err := s.SaveChannels(in); err != nil {
		t.Fatal(err)
	}
	in[0].ID = "изменено"

	got, _ := s.LoadChannels()
	if got[0].ID != "1" {
		t.Fatalf("Store разделяет срез с вызывающим: %v", got)
	}
}

func TestStaleTempFilesRemovedOnOpen(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	stale := []string{"state.json.123", "token.bin.456"}
	keep := []string{"state.json.bad", "twixp.log", "cache.789"}
	for _, name := range append(append([]string{}, stale...), keep...) {
		p := filepath.Join(dir, name)
		writeFile(t, p, "x")
		os.Chtimes(p, old, old)
	}

	mustNew(t, dir)

	for _, name := range stale {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s должен быть удалён", name)
		}
	}
	for _, name := range keep {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s трогать нельзя: %v", name, err)
		}
	}
}

const legacyState = `{"token":{"AccessToken":"a","RefreshToken":"r"},"channels":[{"ID":"1"}]}`

func TestLegacyMigration(t *testing.T) {
	fakeCrypto(t)
	root := t.TempDir()
	dir, legacy := filepath.Join(root, "new"), filepath.Join(root, "data")
	writeFile(t, filepath.Join(legacy, "state.json"), legacyState)

	s := mustNew(t, dir, legacy)
	if tok, err := s.LoadToken(); err != nil || tok.RefreshToken != "r" {
		t.Fatalf("токен после миграции: %+v, %v", tok, err)
	}
	if strings.Contains(readFile(t, filepath.Join(dir, "state.json")), "RefreshToken") {
		t.Fatal("в новом state.json не должно быть открытого токена")
	}
	if _, err := os.Stat(filepath.Join(legacy, "state.json")); !os.IsNotExist(err) {
		t.Fatal("старый файл с открытым токеном должен быть удалён")
	}
}

// Миграция не смогла зашифровать токен: он остаётся открытым в двух
// местах. Выход обязан стереть его отовсюду, иначе после перезапуска
// пользователь снова окажется залогиненным.
func TestClearTokenRemovesPlaintextAfterFailedMigration(t *testing.T) {
	brokenCrypto(t)
	root := t.TempDir()
	dir, legacy := filepath.Join(root, "new"), filepath.Join(root, "data")
	writeFile(t, filepath.Join(legacy, "state.json"), legacyState)

	s := mustNew(t, dir, legacy)
	if tok, err := s.LoadToken(); err != nil || tok.RefreshToken != "r" {
		t.Fatalf("токен должен работать в памяти: %+v, %v", tok, err)
	}
	if _, err := os.Stat(filepath.Join(legacy, "state.json")); err != nil {
		t.Fatal("пока токен не перенесён, источник миграции удалять нельзя")
	}

	if err := s.ClearToken(); err != nil {
		t.Fatal(err)
	}
	// Любое последующее сохранение не должно вернуть токен в файл.
	if err := s.SaveChannels([]domain.Channel{{ID: "1"}}); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(readFile(t, filepath.Join(dir, "state.json")), "RefreshToken") {
		t.Fatal("после выхода в state.json остался открытый токен")
	}
	if _, err := os.Stat(filepath.Join(legacy, "state.json")); !os.IsNotExist(err) {
		t.Fatal("после выхода старый файл с открытым токеном должен быть удалён")
	}

	fakeCrypto(t)
	if _, err := mustNew(t, dir, legacy).LoadToken(); err != app.ErrNoToken {
		t.Fatalf("после выхода и перезапуска токена быть не должно: %v", err)
	}
}

// Открытый токен в самом state.json (без смены каталога): выход стирает и его.
func TestClearTokenRemovesPlaintextInPlace(t *testing.T) {
	brokenCrypto(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "state.json"), legacyState)

	s := mustNew(t, dir)
	if err := s.ClearToken(); err != nil {
		t.Fatal(err)
	}
	var st state
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, "state.json"))), &st); err != nil {
		t.Fatal(err)
	}
	if st.Token != nil {
		t.Fatal("после выхода в state.json остался токен")
	}
	if len(st.Channels) != 1 {
		t.Fatalf("каналы при выходе терять нельзя: %v", st.Channels)
	}
}

// Шифрование заработало (например, в следующем запуске): новый токен
// уходит в token.bin, а открытый из state.json убирается.
func TestSaveTokenDropsLeftoverPlaintext(t *testing.T) {
	brokenCrypto(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "state.json"), legacyState)
	s := mustNew(t, dir)

	fakeCrypto(t)
	if err := s.SaveToken(domain.Token{AccessToken: "b", RefreshToken: "r2"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readFile(t, filepath.Join(dir, "state.json")), "RefreshToken") {
		t.Fatal("открытый токен должен быть убран из state.json")
	}
	if tok, err := mustNew(t, dir).LoadToken(); err != nil || tok.RefreshToken != "r2" {
		t.Fatalf("после перезапуска: %+v, %v", tok, err)
	}
}

func TestSettingsDefaultsAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := mustNew(t, dir)
	def := domain.DefaultSettings()
	if s.LoadSettings() != def {
		t.Fatal("без файла — настройки по умолчанию")
	}
	changed := def
	changed.TrayHintShown = !def.TrayHintShown
	if err := s.SaveSettings(changed); err != nil {
		t.Fatal(err)
	}
	if mustNew(t, dir).LoadSettings() != changed {
		t.Fatal("настройки не пережили перезапуск")
	}
}

// Ошибка типов (а не синтаксиса) — json.Unmarshal успевает заполнить часть
// полей; из такого файла не должно подхватиться ничего.
func TestCorruptStateTypeErrorNotPartiallyLoaded(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "state.json"), `{"channels":[{"ID":"1"}],"settings":5}`)

	s := mustNew(t, dir)
	if ch, _ := s.LoadChannels(); len(ch) != 0 {
		t.Fatalf("каналы из повреждённого файла: %v", ch)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json.bad")); err != nil {
		t.Fatal("файл должен быть отложен в state.json.bad")
	}
}
