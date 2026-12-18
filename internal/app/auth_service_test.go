package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"twixp/internal/domain"
)

// authStore — TokenStore в памяти с соблюдением контракта Save (токен
// виден в Load даже при ошибке записи).
type authStore struct {
	mu       sync.Mutex
	tok      *domain.Token
	saveErr  error
	clearErr error // Clear не удаётся и токен остаётся
	saves    int
	clears   int
}

func (s *authStore) Load() (domain.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok == nil {
		return domain.Token{}, ErrNoToken
	}
	return *s.tok, nil
}

func (s *authStore) Save(t domain.Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tok = &t
	s.saves++
	return s.saveErr
}

func (s *authStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clears++
	if s.clearErr != nil {
		return s.clearErr
	}
	s.tok = nil
	return nil
}

func (s *authStore) current() *domain.Token {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tok
}

// authRefresher — TokenRefresher с подсчётом вызовов.
type authRefresher struct {
	mu    sync.Mutex
	calls int
	delay time.Duration
	err   error
	next  int
}

func (r *authRefresher) Refresh(rt string) (domain.Token, error) {
	r.mu.Lock()
	r.calls++
	r.next++
	n, err, delay := r.next, r.err, r.delay
	r.mu.Unlock()

	time.Sleep(delay)
	if err != nil {
		return domain.Token{}, err
	}
	return domain.Token{
		AccessToken:  "access-" + string(rune('0'+n)),
		RefreshToken: "refresh-" + string(rune('0'+n)),
		ExpiresAt:    time.Now().Add(time.Hour),
	}, nil
}

func (r *authRefresher) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// authFlowFunc — AuthFlow из функции.
type authFlowFunc func(ctx context.Context, onPrompt func(domain.DeviceCode)) (domain.Token, error)

func (f authFlowFunc) Authorize(ctx context.Context, onPrompt func(domain.DeviceCode)) (domain.Token, error) {
	return f(ctx, onPrompt)
}

var noFlow = authFlowFunc(func(context.Context, func(domain.DeviceCode)) (domain.Token, error) {
	return domain.Token{}, errors.New("интерактивный вход не ожидался")
})

// refreshFailure — ошибка refresh с признаками, как у auth.TokenError.
type refreshFailure struct{ temporary, invalidGrant bool }

func (e refreshFailure) Error() string      { return "refresh failed" }
func (e refreshFailure) Temporary() bool    { return e.temporary }
func (e refreshFailure) InvalidGrant() bool { return e.invalidGrant }

func expiredToken() *domain.Token {
	return &domain.Token{AccessToken: "old", RefreshToken: "rt-old", ExpiresAt: time.Now().Add(-time.Minute)}
}

func prompt(domain.DeviceCode) {}

func TestValidTokenReused(t *testing.T) {
	tok := &domain.Token{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour)}
	ref := &authRefresher{}
	s := NewAuthService(&authStore{tok: tok}, noFlow, ref)

	got, err := s.TryReuse()
	if err != nil || got.AccessToken != "a" || ref.count() != 0 {
		t.Fatalf("%+v, %v, refresh %d", got, err, ref.count())
	}
}

func TestNoTokenNoPrompt(t *testing.T) {
	s := NewAuthService(&authStore{}, noFlow, &authRefresher{})
	if _, err := s.TryReuse(); err != ErrNoReusableToken {
		t.Fatalf("TryReuse: %v", err)
	}
	if _, err := s.EnsureAuthenticated(nil); err != ErrNoReusableToken {
		t.Fatalf("EnsureAuthenticated(nil): %v", err)
	}
}

func TestConcurrentCallersShareOneRefresh(t *testing.T) {
	store := &authStore{tok: expiredToken()}
	ref := &authRefresher{delay: 20 * time.Millisecond}
	s := NewAuthService(store, noFlow, ref)

	const n = 10
	var wg sync.WaitGroup
	tokens := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tok, err := s.EnsureAuthenticated(nil)
			tokens[i], errs[i] = tok.AccessToken, err
		}(i)
	}
	wg.Wait()

	if ref.count() != 1 {
		t.Fatalf("refresh вызван %d раз, одноразовый refresh token допускает один", ref.count())
	}
	for i := range tokens {
		if errs[i] != nil || tokens[i] != "access-1" {
			t.Fatalf("вызов %d: %q, %v", i, tokens[i], errs[i])
		}
	}
}

func TestRefreshSaveFailureKeepsTokenInMemory(t *testing.T) {
	store := &authStore{tok: expiredToken(), saveErr: errors.New("диск полон")}
	ref := &authRefresher{}
	s := NewAuthService(store, noFlow, ref)

	first, err := s.TryReuse()
	if err != nil || first.AccessToken != "access-1" {
		t.Fatalf("%+v, %v", first, err)
	}
	second, err := s.TryReuse()
	if err != nil || second.AccessToken != "access-1" || ref.count() != 1 {
		t.Fatalf("свежий токен должен жить в памяти без повторного refresh: %+v, %v, refresh %d", second, err, ref.count())
	}
}

func TestTemporaryRefreshFailureIsUnavailable(t *testing.T) {
	store := &authStore{tok: expiredToken()}
	ref := &authRefresher{err: refreshFailure{temporary: true}}
	authorized := false
	flow := authFlowFunc(func(context.Context, func(domain.DeviceCode)) (domain.Token, error) {
		authorized = true
		return domain.Token{}, errors.New("не должен вызываться")
	})
	s := NewAuthService(store, flow, ref)
	clock := time.Now()
	s.now = func() time.Time { return clock }

	if _, err := s.TryReuse(); err != ErrAuthUnavailable {
		t.Fatalf("TryReuse: %v, ожидали ErrAuthUnavailable", err)
	}
	if _, err := s.EnsureAuthenticated(prompt); err != ErrAuthUnavailable {
		t.Fatalf("EnsureAuthenticated: %v, ожидали ErrAuthUnavailable", err)
	}
	if authorized {
		t.Fatal("при временном сбое интерактивный вход не нужен")
	}
	if tok := store.current(); tok == nil || tok.RefreshToken != "rt-old" {
		t.Fatal("токен при временном сбое должен остаться в хранилище")
	}
	if ref.count() != 1 {
		t.Fatalf("в пределах паузы повторных походов в сеть быть не должно: %d", ref.count())
	}

	// Пауза прошла, сеть вернулась.
	clock = clock.Add(refreshCooldown)
	ref.mu.Lock()
	ref.err = nil
	ref.mu.Unlock()
	if tok, err := s.TryReuse(); err != nil || tok.AccessToken != "access-2" {
		t.Fatalf("после паузы refresh должен повториться: %+v, %v", tok, err)
	}
}

// Вызовы, вставшие в очередь, пока шёл неудачный refresh, не повторяют
// его каждый со своим сетевым таймаутом.
func TestQueuedCallersDoNotRepeatFailedRefresh(t *testing.T) {
	store := &authStore{tok: expiredToken()}
	ref := &authRefresher{err: refreshFailure{temporary: true}, delay: 30 * time.Millisecond}
	s := NewAuthService(store, noFlow, ref)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.EnsureAuthenticated(nil); err != ErrAuthUnavailable {
				t.Errorf("ожидали ErrAuthUnavailable, получили %v", err)
			}
		}()
	}
	wg.Wait()
	if ref.count() != 1 {
		t.Fatalf("refresh вызван %d раз", ref.count())
	}
}

func TestInvalidGrantClearsToken(t *testing.T) {
	store := &authStore{tok: expiredToken()}
	ref := &authRefresher{err: refreshFailure{invalidGrant: true}}
	authorized := 0
	flow := authFlowFunc(func(context.Context, func(domain.DeviceCode)) (domain.Token, error) {
		authorized++
		return domain.Token{AccessToken: "fresh", RefreshToken: "rt-fresh"}, nil
	})
	s := NewAuthService(store, flow, ref)

	if _, err := s.TryReuse(); err != ErrNoReusableToken {
		t.Fatalf("TryReuse: %v, ожидали ErrNoReusableToken", err)
	}
	if store.current() != nil {
		t.Fatal("отвергнутый refresh token должен быть стёрт из хранилища")
	}
	if _, err := s.TryReuse(); err != ErrNoReusableToken || ref.count() != 1 {
		t.Fatalf("мёртвый токен не должен уходить в сеть повторно: %v, refresh %d", err, ref.count())
	}

	tok, err := s.EnsureAuthenticated(prompt)
	if err != nil || tok.AccessToken != "fresh" || authorized != 1 {
		t.Fatalf("после отказа — обычный вход: %+v, %v, authorize %d", tok, err, authorized)
	}
	if cur := store.current(); cur == nil || cur.AccessToken != "fresh" {
		t.Fatal("токен нового входа должен сохраниться")
	}
}

// Окончательная ошибка без признака InvalidGrant (например, нечитаемый
// ответ): токен не стирается, но и в сеть с ним больше не ходим.
func TestUnknownRefreshErrorNotRetried(t *testing.T) {
	store := &authStore{tok: expiredToken()}
	ref := &authRefresher{err: errors.New("разобрать ответ")}
	s := NewAuthService(store, noFlow, ref)

	for i := 0; i < 3; i++ {
		if _, err := s.TryReuse(); err != ErrNoReusableToken {
			t.Fatalf("TryReuse: %v", err)
		}
	}
	if ref.count() != 1 {
		t.Fatalf("refresh вызван %d раз", ref.count())
	}
	if store.current() == nil {
		t.Fatal("при непонятной ошибке хранилище не трогаем")
	}
}

func TestMarkInvalidByValue(t *testing.T) {
	valid := &domain.Token{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour)}
	store := &authStore{tok: valid}
	ref := &authRefresher{}
	s := NewAuthService(store, noFlow, ref)

	s.MarkInvalid(domain.Token{AccessToken: "чужой"})
	if tok, _ := s.TryReuse(); tok.AccessToken != "a" || ref.count() != 0 {
		t.Fatal("инвалидация другого значения не должна задевать текущий токен")
	}

	s.MarkInvalid(*valid)
	tok, err := s.TryReuse()
	if err != nil || tok.AccessToken != "access-1" || ref.count() != 1 {
		t.Fatalf("после 401 — refresh: %+v, %v, refresh %d", tok, err, ref.count())
	}
}

// Интерактивный вход идёт минутами и не должен держать тихие вызовы.
func TestAuthorizeDoesNotBlockSilentCallers(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	flow := authFlowFunc(func(ctx context.Context, _ func(domain.DeviceCode)) (domain.Token, error) {
		close(started)
		<-release
		return domain.Token{AccessToken: "fresh"}, nil
	})
	s := NewAuthService(&authStore{}, flow, &authRefresher{})

	done := make(chan error, 1)
	go func() {
		_, err := s.EnsureAuthenticated(prompt)
		done <- err
	}()
	<-started

	quick := make(chan error, 1)
	go func() {
		_, err := s.EnsureAuthenticated(nil)
		quick <- err
	}()
	select {
	case err := <-quick:
		if err != ErrNoReusableToken {
			t.Fatalf("тихий вызов во время входа: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("тихий вызов заблокирован интерактивным входом")
	}
	s.MarkInvalid(domain.Token{AccessToken: "x"}) // тоже не должен висеть

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if tok, err := s.TryReuse(); err != nil || tok.AccessToken != "fresh" {
		t.Fatalf("после входа: %+v, %v", tok, err)
	}
}

// Второй интерактивный вызов ждёт первый и получает его токен, а не
// запускает второй вход.
func TestSecondInteractiveCallerWaits(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	flow := authFlowFunc(func(ctx context.Context, _ func(domain.DeviceCode)) (domain.Token, error) {
		calls++
		close(started)
		<-release
		return domain.Token{AccessToken: "fresh"}, nil
	})
	s := NewAuthService(&authStore{}, flow, nil)

	results := make(chan string, 2)
	go func() {
		tok, _ := s.EnsureAuthenticated(prompt)
		results <- tok.AccessToken
	}()
	<-started
	go func() {
		tok, _ := s.EnsureAuthenticated(prompt)
		results <- tok.AccessToken
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)

	for i := 0; i < 2; i++ {
		if got := <-results; got != "fresh" {
			t.Fatalf("результат %q", got)
		}
	}
	if calls != 1 {
		t.Fatalf("Authorize вызван %d раз", calls)
	}
}

func TestLogoutCancelsAuthorize(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	flow := authFlowFunc(func(ctx context.Context, _ func(domain.DeviceCode)) (domain.Token, error) {
		close(started)
		<-ctx.Done()
		<-finish
		// Ответ Twitch пришёл одновременно с отменой.
		return domain.Token{AccessToken: "late"}, nil
	})
	store := &authStore{}
	s := NewAuthService(store, flow, nil)

	done := make(chan error, 1)
	go func() {
		_, err := s.EnsureAuthenticated(prompt)
		done <- err
	}()
	<-started

	logout := make(chan error, 1)
	go func() { logout <- s.Logout() }()
	select {
	case err := <-logout:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Logout ждёт окончания интерактивного входа")
	}
	close(finish)

	if err := <-done; err != ErrAuthCanceled {
		t.Fatalf("вход, отменённый выходом: %v, ожидалась ErrAuthCanceled", err)
	}
	if store.current() != nil {
		t.Fatal("токен входа, отменённого выходом, сохранять нельзя")
	}
}

// «Отмена» на странице входа прерывает ожидание кода, не трогая
// сохранённый токен, и следующий вход начинается заново.
func TestCancelAuthorize(t *testing.T) {
	started := make(chan struct{}, 2)
	calls := 0
	flow := authFlowFunc(func(ctx context.Context, onPrompt func(domain.DeviceCode)) (domain.Token, error) {
		calls++
		started <- struct{}{}
		if calls == 1 {
			<-ctx.Done()
			return domain.Token{}, ctx.Err()
		}
		return domain.Token{AccessToken: "second"}, nil
	})
	store := &authStore{}
	s := NewAuthService(store, flow, nil)

	s.CancelAuthorize() // без идущего входа — ничего не делает

	done := make(chan error, 1)
	go func() {
		_, err := s.EnsureAuthenticated(prompt)
		done <- err
	}()
	<-started
	s.CancelAuthorize()

	select {
	case err := <-done:
		if err != ErrAuthCanceled {
			t.Fatalf("отменённый вход: %v, ожидалась ErrAuthCanceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CancelAuthorize не прервал вход")
	}
	if store.clears != 0 {
		t.Fatal("отмена входа не должна стирать сохранённый токен")
	}

	tok, err := s.EnsureAuthenticated(prompt)
	if err != nil || tok.AccessToken != "second" {
		t.Fatalf("вход после отмены: %+v, %v", tok, err)
	}
}

// Стереть отвергнутый токен не удалось — в сеть с ним всё равно больше
// не ходим.
func TestInvalidGrantNotRetriedWhenClearFails(t *testing.T) {
	store := &authStore{tok: expiredToken(), clearErr: errors.New("диск")}
	ref := &authRefresher{err: refreshFailure{invalidGrant: true}}
	s := NewAuthService(store, noFlow, ref)

	for i := 0; i < 3; i++ {
		if _, err := s.TryReuse(); err != ErrNoReusableToken {
			t.Fatalf("TryReuse: %v", err)
		}
	}
	if ref.count() != 1 {
		t.Fatalf("refresh вызван %d раз", ref.count())
	}
}

// Вызов, вставший в очередь до неудачного refresh, получает
// ErrAuthUnavailable, даже если пауза refreshCooldown к моменту, когда он
// дождался s.mu, уже истекла: результат свежий, повторять незачем.
func TestQueuedCallerReusesFailureAfterCooldown(t *testing.T) {
	base := time.Now()
	var clockMu sync.Mutex
	failed, afterFail := false, 0
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		if !failed {
			return base
		}
		afterFail++
		if afterFail == 1 {
			return base.Add(time.Second) // момент сбоя
		}
		return base.Add(time.Hour) // пауза давно прошла
	}

	store := &authStore{tok: expiredToken()}
	entered := make(chan struct{})
	calls := 0
	ref := refresherFunc(func(string) (domain.Token, error) {
		clockMu.Lock()
		calls++
		n := calls
		clockMu.Unlock()
		if n == 1 {
			<-entered
			time.Sleep(20 * time.Millisecond) // второй вызов встаёт на s.mu
			clockMu.Lock()
			failed = true
			clockMu.Unlock()
		}
		return domain.Token{}, refreshFailure{temporary: true}
	})
	s := NewAuthService(store, noFlow, ref)
	s.now = now

	first := make(chan error, 1)
	go func() { _, err := s.TryReuse(); first <- err }()
	for {
		clockMu.Lock()
		started := calls > 0
		clockMu.Unlock()
		if started {
			break
		}
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() { _, err := s.TryReuse(); second <- err }()
	time.Sleep(5 * time.Millisecond)
	close(entered)

	if err := <-first; err != ErrAuthUnavailable {
		t.Fatalf("первый: %v", err)
	}
	if err := <-second; err != ErrAuthUnavailable {
		t.Fatalf("второй: %v", err)
	}
	clockMu.Lock()
	defer clockMu.Unlock()
	if calls != 1 {
		t.Fatalf("refresh вызван %d раз", calls)
	}
}

type refresherFunc func(string) (domain.Token, error)

func (f refresherFunc) Refresh(rt string) (domain.Token, error) { return f(rt) }
