package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"twixp/internal/domain"
)

// ErrNoReusableToken — TryReuse не смог воспользоваться сохранённым
// токеном (ни он сам не годен, ни тихий refresh не прошёл), и по
// определению TryReuse не идёт дальше в интерактивный AuthFlow.
// Сигнал вызывающему коду: показывать пользователю способ войти самому
// (кнопку, ссылку — что уместно в конкретном UI).
//
// Тот же самый сигнал отдаёт и EnsureAuthenticated(nil) — вызов с nil
// onPrompt семантически и есть "тихая попытка, без интерактива", то
// есть TryReuse под другим именем (см. EnsureAuthenticated).
var ErrNoReusableToken = errors.New("нет токена, который можно тихо переиспользовать")

// ErrAuthUnavailable — сохранённый токен есть, но обновить его сейчас не
// удалось по временной причине: нет сети, таймаут, сервер Twitch
// перегружен (429) или сбоит (5xx). Входить заново НЕ нужно — токен
// сохранён и пригодится, как только связь вернётся; вызывающему коду
// стоит показать "нет связи" и повторить позже.
var ErrAuthUnavailable = errors.New("сервер авторизации Twitch недоступен, повторите позже")

// ErrAuthCanceled — интерактивный вход отменён (CancelAuthorize, Logout).
var ErrAuthCanceled = errors.New("вход отменён")

// refreshCooldown — сколько после временного сбоя refresh отвечать
// ErrAuthUnavailable, не ходя в сеть. Без паузы каждый вызов (а helix
// просит токен на каждый запрос) заново ждал бы сетевой таймаут под s.mu.
const refreshCooldown = 5 * time.Second

// invalidGrantError — как AuthService узнаёт, что TokenRefresher получил
// окончательный отказ (refresh token отозван, истёк, уже использован),
// не зная его реализации (app не импортирует infra). Временный сбой
// распознаётся по Temporary() (isTemporary, errors.go). Ошибка без этих
// признаков считается окончательной.
type invalidGrantError interface{ InvalidGrant() bool }

func isInvalidGrant(err error) bool {
	g, ok := err.(invalidGrantError)
	return ok && g.InvalidGrant()
}

// AuthService гарантирует, что у приложения есть рабочий OAuth-токен:
// переиспользует сохранённый, если он ещё действителен, пробует тихо
// обновить его по refresh token, и только если это не сработало —
// запускает AuthFlow заново.
//
// EnsureAuthenticated безопасен для конкурентных вызовов из разных
// горутин (например, основной поток при отправке сообщения и фоновый
// eventsub.Hub при пересоздании подписок после обрыва — оба дёргают
// один и тот же TokenProvider). Это не факультативная предосторожность:
// Twitch выдаёт refresh token одноразовым, и если две горутины увидят
// один и тот же протухший токен одновременно, обе попытаются
// обновиться по одному и тому же refresh token — выиграет только
// первая, вторая получит invalid_grant. Мьютекс сериализует
// последовательность load→refresh→save, так что вторая горутина,
// дождавшись своей очереди, увидит уже обновлённый (и сохранённый
// первой) токен на шаге Load и вернёт его, не трогая refresher вовсе.
//
// Интерактивный AuthFlow (минуты, пока пользователь вводит код) идёт
// БЕЗ s.mu: иначе тихие вызовы (helix, переподписка) стояли бы в очереди
// всё это время. Гонки за refresh token тут нет: Authorize запускается,
// только когда годного refresh token уже нет, а сохранение его
// результата снова идёт под s.mu.
type AuthService struct {
	store     TokenStore
	flow      AuthFlow
	refresher TokenRefresher
	now       func() time.Time

	mu sync.Mutex
	// invalidAccessToken — access token, о котором MarkInvalid сообщил,
	// что сервер его отверг живым 401. Сравнение по значению, а не
	// булев флаг: если между тем как вызывающий код получил токен и
	// тем как пожаловался на 401 токен успел смениться (например, его
	// обновил параллельный вызов), инвалидация не должна задеть уже
	// свежий токен — она просто ни с чем не совпадёт.
	invalidAccessToken string

	// deadRefreshToken — refresh token, который сервер окончательно
	// отверг. Из хранилища он стирается, но если стереть не удалось,
	// этот же токен всё равно больше не отправляется в сеть.
	deadRefreshToken string

	// refreshFailedAt — когда refresh последний раз не удался по
	// временной причине (нулевое — сбоя не было). Вызовы, вставшие в
	// очередь за s.mu до этого момента, и вызовы в течение
	// refreshCooldown после него сразу получают ErrAuthUnavailable.
	refreshFailedAt time.Time

	// authDone — не nil, пока идёт интерактивный Authorize; закрывается
	// по его завершении (другой интерактивный вызов ждёт на нём).
	// cancelAuthorize отменяет этот Authorize (см. CancelAuthorize,
	// Logout). authGen растёт с каждой отменой: результат входа, начатого
	// до неё, не сохраняется.
	authDone        chan struct{}
	cancelAuthorize context.CancelFunc
	authGen         uint64
}

// NewAuthService связывает AuthService с конкретной парой store/flow
// и опциональным refresher'ом (может быть nil — тогда обновление
// токена всегда идёт через полный AuthFlow).
//
// store и flow обязательны — паникуем сразу, а не откладываем до
// первого вызова: без них AuthService не может сделать буквально
// ничего полезного, и был бы разве что вводящим в заблуждение nil-panic
// где-то в глубине EnsureAuthenticated вместо понятного сообщения
// прямо в точке создания.
func NewAuthService(store TokenStore, flow AuthFlow, refresher TokenRefresher) *AuthService {
	if store == nil {
		panic("app.NewAuthService: store is nil")
	}
	if flow == nil {
		panic("app.NewAuthService: flow is nil")
	}
	return &AuthService{store: store, flow: flow, refresher: refresher, now: time.Now}
}

// EnsureAuthenticated возвращает рабочий токен.
//
// Порядок попыток: (1) сохранённый токен, если он ещё не истёк;
// (2) тихое обновление по refresh token, если он есть и задан
// refresher — пользователь ничего не видит; (3) полный AuthFlow —
// последнее средство, требующее похода в браузер.
//
// Если refresh не прошёл по временной причине (нет сети, 5xx, 429),
// возвращается ErrAuthUnavailable и шаг (3) не запускается: токен жив,
// входить заново незачем. Если сервер отверг refresh token
// окончательно, он стирается из хранилища, и дальше — как без токена.
//
// Любая ошибка загрузки сохранённого токена (в том числе ErrNoToken)
// трактуется одинаково — как "токена нет".
//
// onPrompt == nil означает "интерактив невозможен, показывать код
// некому" (см. AuthFlow.Authorize) — в этом случае шаг (3) не
// запускается вовсе: EnsureAuthenticated(nil) эквивалентен TryReuse()
// и возвращает ErrNoReusableToken, если шаги (1)/(2) не сработали.
// Именно так этот метод и используется как TokenProvider для
// helix.Client (см. bootstrap) — там нет UI-контекста для
// интерактивного входа.
//
// Если интерактивный вход уже идёт (другой вызов с onPrompt != nil),
// вызов ждёт его завершения и затем начинает заново с шага (1).
func (s *AuthService) EnsureAuthenticated(onPrompt func(domain.DeviceCode)) (domain.Token, error) {
	entered := s.now()
	s.mu.Lock()

	for {
		token, err := s.tryReuseLocked(entered)
		if err == nil || err == ErrAuthUnavailable || onPrompt == nil {
			s.mu.Unlock()
			return token, err
		}
		if s.authDone == nil {
			break
		}
		done := s.authDone
		s.mu.Unlock()
		<-done
		entered = s.now()
		s.mu.Lock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.authDone = done
	s.cancelAuthorize = cancel
	gen := s.authGen
	s.mu.Unlock()

	token, err := s.flow.Authorize(ctx, onPrompt)
	cancel() // не течь context'ами при возврате без отмены

	s.mu.Lock()
	defer s.mu.Unlock()
	s.authDone = nil
	s.cancelAuthorize = nil
	close(done)

	if gen != s.authGen {
		// Пока пользователь вводил код, вход отменили (CancelAuthorize,
		// Logout) — токен не сохраняем и не отдаём.
		return domain.Token{}, ErrAuthCanceled
	}
	if err != nil {
		return domain.Token{}, fmt.Errorf("authorize: %v", err)
	}

	if err := s.store.Save(token); err != nil {
		// Пользователь только что прошёл полный интерактивный вход в
		// браузере, Twitch выдал рабочий токен — терять его из-за того,
		// что диск не принял запись, нельзя ни в коем случае: без этого
		// пользователь и поработать не смог бы (токен потерян), и
		// заново логиниться пришлось бы на пустом месте. Персистентность
		// — это только про переживание перезапуска, а не про то, можно
		// ли пользоваться токеном прямо сейчас; теряем её одну, а не всё
		// сразу.
		log.Println("сохранить токен:", err)
	}

	s.invalidAccessToken = ""
	s.refreshFailedAt = time.Time{}
	return token, nil
}

// TryReuse — то же самое, что первые два шага EnsureAuthenticated
// (сохранённый токен / тихий refresh), но НИКОГДА не идёт дальше в
// интерактивный AuthFlow. Нужен composition root'у: на старте
// приложения можно попробовать тихо войти по тому, что уже сохранено
// с прошлого раза, и только если это не получилось — показать
// пользователю способ войти самому.
//
// Ошибки: ErrNoReusableToken — нужен вход; ErrAuthUnavailable — токен
// есть, но сейчас нет связи с Twitch, повторить позже.
func (s *AuthService) TryReuse() (domain.Token, error) {
	entered := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.tryReuseLocked(entered)
}

// tryReuseLocked — общая часть EnsureAuthenticated и TryReuse. Вызывать
// только под s.mu: делит с EnsureAuthenticated единую атомарную
// последовательность load→refresh→save (см. шапку AuthService).
// entered — когда вызывающий начал ждать s.mu: если за это время
// refresh уже провалился по временной причине, повторять его незачем.
//
// Возвращает токен либо ErrNoReusableToken / ErrAuthUnavailable.
func (s *AuthService) tryReuseLocked(entered time.Time) (domain.Token, error) {
	token, err := s.store.Load()
	if err != nil {
		return domain.Token{}, ErrNoReusableToken
	}
	if !token.Expired() && token.AccessToken != s.invalidAccessToken {
		return token, nil
	}
	if token.RefreshToken == "" || s.refresher == nil || token.RefreshToken == s.deadRefreshToken {
		return domain.Token{}, ErrNoReusableToken
	}

	if !s.refreshFailedAt.IsZero() &&
		(!s.refreshFailedAt.Before(entered) || s.now().Sub(s.refreshFailedAt) < refreshCooldown) {
		return domain.Token{}, ErrAuthUnavailable
	}

	refreshed, refreshErr := s.refresher.Refresh(token.RefreshToken)
	if refreshErr != nil {
		// Не молчим: иначе пользователь видел бы просто страницу
		// входа или "нет связи", а в логе не было бы ни слова почему.
		log.Println("обновить токен:", refreshErr)

		switch {
		case isInvalidGrant(refreshErr):
			// Токен отозван или уже использован: стираем, чтобы ни этот
			// процесс, ни следующий запуск не стучались с ним в сеть.
			s.deadRefreshToken = token.RefreshToken
			if err := s.store.Clear(); err != nil {
				log.Println("стереть отвергнутый токен:", err)
			}
			return domain.Token{}, ErrNoReusableToken
		case isTemporary(refreshErr):
			s.refreshFailedAt = s.now()
			return domain.Token{}, ErrAuthUnavailable
		default:
			// Непонятный ответ: refresh token мог быть уже израсходован,
			// повторять с ним не стоит. В хранилище оставляем — вдруг
			// это сбой разбора, а не токена; следующий запуск попробует.
			s.deadRefreshToken = token.RefreshToken
			return domain.Token{}, ErrNoReusableToken
		}
	}
	s.refreshFailedAt = time.Time{}

	// Refresh token у Twitch одноразовый: старый уже недействителен,
	// а refreshed — единственный действующий токен. Поэтому даже если
	// сохранить его на диск не удалось, выбрасывать его нельзя: вернув
	// "токена нет", мы заставили бы пользователя проходить вход
	// заново при том, что работающий токен у нас на руках. Контракт
	// TokenStore.Save — после вызова токен виден в Load, даже когда
	// запись на диск не удалась, — как раз для этого (в рамках сессии
	// всё работает; после перезапуска, если диск так и не заработал,
	// придётся войти заново — неудобно, но не потеря данных).
	if saveErr := s.store.Save(refreshed); saveErr != nil {
		log.Println("сохранить обновлённый токен (работаем с ним в памяти):", saveErr)
	}
	s.invalidAccessToken = ""
	return refreshed, nil
}

// MarkInvalid сообщает, что access token, который EnsureAuthenticated
// ранее выдал вызывающему коду, был отвергнут сервером живым 401 —
// несмотря на то, что по нашим собственным часам (Token.Expired) он
// ещё должен был быть рабочим. Причины бывают разные: токен отозвали
// вручную, рассинхронизировались часы, сервер укоротил его жизнь и
// т.п. — конкретная причина AuthService не важна, важно, что доверять
// больше не стоит.
//
// После вызова следующий EnsureAuthenticated не станет отдавать этот
// же токен по быстрому пути, даже если Expired() всё ещё говорит
// "нет" — пойдёт по цепочке refresh→AuthFlow ровно так же, как при
// обычном истечении.
func (s *AuthService) MarkInvalid(tok domain.Token) {
	if tok.AccessToken == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.invalidAccessToken = tok.AccessToken
}

// Logout удаляет сохранённый токен, вынуждая пройти авторизацию заново
// при следующем вызове EnsureAuthenticated.
//
// Если прямо сейчас идёт интерактивный AuthFlow (пользователь ещё не
// ввёл код), он отменяется через ctx, а его результат, если всё же
// успеет прийти, не сохраняется (см. authGen).
func (s *AuthService) Logout() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancelAuthorize != nil {
		s.cancelAuthorize()
	}
	s.authGen++
	s.invalidAccessToken = ""
	s.refreshFailedAt = time.Time{}
	return s.store.Clear()
}

// CancelAuthorize прерывает идущий интерактивный вход (пользователь
// нажал «Отмена»): EnsureAuthenticated, ждущий кода, возвращает
// ErrAuthCanceled, а токен, если всё же успеет прийти, не
// сохраняется. Сохранённый токен не трогает. Без идущего входа ничего
// не делает.
func (s *AuthService) CancelAuthorize() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancelAuthorize == nil {
		return
	}
	s.cancelAuthorize()
	s.authGen++
}
