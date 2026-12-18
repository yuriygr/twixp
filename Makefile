# TwiXP — Twitch-чат клиент для Windows XP.
#
# Единственная цель сборки в этом репозитории — GUI-приложение под
# Windows (терминальный клиент выделен в отдельный форк). Из-за
# internal/ui (lxn/walk) main.go и config.go собираются только под
# GOOS=windows и требуют отдельный GOPATH с запиненными до 24.08.2018
# версиями lxn/walk/lxn/win/govaluate.v3, GO111MODULE=off — см.
# контекст проекта. Ядро (domain/app/infra) от этого не зависит и
# продолжает жить на go.mod + современном Go, поэтому vet-core работает
# без всякого кросс-компильного антуража.
#
# GO_XP указывает на настоящий Go 1.10.8 для финальной сборки — тот же
# способ его добыть, что и в CI (.github/workflows/release.yml):
#   go install golang.org/dl/go1.10.8@latest && go1.10.8 download
# По умолчанию ожидается в PATH под этим именем; свой путь — через
# `make build GO_XP=/путь/до/go1.10.8`. Если такого бинарника ещё нет
# под рукой, build упадёт с понятной подсказкой — check тем временем
# даёт быструю проверку компиляции текущим (современным) Go, без него.

GO        ?= go
GO_XP     ?= go1.10.8
BIN_DIR   ?= bin
GOPATH_XP ?= $(CURDIR)/.gopath-xp

# Ядро проверяется с отдельным минимальным go.core.mod, а не с основным
# go.mod: в том прописаны replace на ../github.com/lxn/walk и прочие
# GUI-зависимости (нужны редактору/gopls, см. комментарий в go.mod), а
# современный go проверяет их наличие на диске при ЛЮБОЙ команде — даже
# если пакет их не импортирует. На чистой машине/в CI этих каталогов
# нет, и go vet падал бы ещё до начала проверки. У ядра внешних
# зависимостей нет вовсе, поэтому его modfile — просто имя модуля.
CORE_MOD = -modfile=go.core.mod

# Коммиты — "канун 24.08.2018": последние перед тем, как lxn/walk начал
# использовать strings.ReplaceAll (Go 1.12), несовместимое с целевым
# Go 1.10.8.
WALK_COMMIT = 1afcf534b52d51572124f079c8fb53b6d5601b0e
WIN_COMMIT  = 785c4956069227e430929ac27bfa26af2ff25dfb

.PHONY: help deps check build clean vet-core fmt test rsrc

help:
	@echo "Ядро (domain/app/infra, текущий Go, без GOPATH):"
	@echo "  make vet-core   — go vet по domain/app/infra/qr"
	@echo "  make test       — go test по domain/app/infra/qr (то же ядро, что и vet-core)"
	@echo "  make fmt        — список неотформатированных файлов во всём репозитории"
	@echo "  make rsrc       — сборка манифеста"
	@echo ""
	@echo "TwiXP (main.go + internal/ui, lxn/walk):"
	@echo "  make deps       — разово стянуть запиненные lxn/walk/lxn/win/govaluate.v3"
	@echo "  make check      — быстрая проверка компиляции текущим Go (без GO_XP)"
	@echo "  make build      — финальная сборка GO_XP=$(GO_XP) в $(BIN_DIR)/twixp.exe"
	@echo "  make clean      — убрать $(BIN_DIR) и $(GOPATH_XP)"

# --- Ядро --------------------------------------------------------------

vet-core:
	$(GO) vet $(CORE_MOD) ./internal/domain/... ./internal/app/... ./internal/infra/... ./internal/lifecycle/... ./internal/qr/...

# Тесты ядра (domain/app/infra): чистая логика, которую можно проверить
# без Windows и GOPATH-тулчейна. Пакеты без тестов go test просто
# пропускает ("no test files"), так что список менять не нужно, когда
# тесты появляются в новом пакете.
test:
	$(GO) test $(CORE_MOD) -race ./internal/domain/... ./internal/app/... ./internal/infra/... ./internal/lifecycle/... ./internal/qr/...

fmt:
	@gofmt -l .

rsrc:
	$(GO) run github.com/akavel/rsrc@v0.10.2 -ico .assets/app.ico -manifest .assets/manifest.xml -arch 386 -o rsrc.syso

# --- TwiXP ---------------------------------------------------------------

# Идемпотентно: повторный make deps ничего не перекачивает, если нужные
# коммиты уже на месте.
deps:
	@mkdir -p $(GOPATH_XP)/src/github.com/lxn $(GOPATH_XP)/src/gopkg.in/Knetic
	@if [ ! -d $(GOPATH_XP)/src/github.com/lxn/walk ]; then \
		git clone --quiet https://github.com/lxn/walk.git $(GOPATH_XP)/src/github.com/lxn/walk; \
	fi
	@git -C $(GOPATH_XP)/src/github.com/lxn/walk checkout --quiet $(WALK_COMMIT)
	@if [ ! -d $(GOPATH_XP)/src/github.com/lxn/win ]; then \
		git clone --quiet https://github.com/lxn/win.git $(GOPATH_XP)/src/github.com/lxn/win; \
	fi
	@git -C $(GOPATH_XP)/src/github.com/lxn/win checkout --quiet $(WIN_COMMIT)
	@if [ ! -d $(GOPATH_XP)/src/gopkg.in/Knetic/govaluate.v3 ]; then \
		git clone --quiet https://github.com/Knetic/govaluate.git $(GOPATH_XP)/src/gopkg.in/Knetic/govaluate.v3; \
	fi
	@ln -sfn $(CURDIR) $(GOPATH_XP)/src/twixp
	@echo "GOPATH_XP готов: $(GOPATH_XP)"

# Быстрая проверка, что main.go/internal/ui компилируются и линкуются в
# настоящий Windows PE — текущим (современным) Go, без ожидания GO_XP.
# НЕ подходит для финального exe: современный Go может молча принять
# то, что упадёт на 1.10.8 (например, случайный strings.ReplaceAll в
# нашем собственном коде).
check: deps
	@test -f config.go || { \
		echo "Нет config.go — скопируйте config.go.example в config.go и впишите свой Twitch Client ID."; \
		exit 1; \
	}
	cd $(GOPATH_XP)/src/twixp && \
	GOPATH=$(GOPATH_XP) GO111MODULE=off GOOS=windows GOARCH=386 \
		$(GO) vet .
	@mkdir -p $(BIN_DIR)
	cd $(GOPATH_XP)/src/twixp && \
	GOPATH=$(GOPATH_XP) GO111MODULE=off GOOS=windows GOARCH=386 \
		$(GO) build -ldflags="-H windowsgui -s -w" -o $(CURDIR)/$(BIN_DIR)/twixp-check.exe .
	@echo "check: собралось текущим Go для GOOS=windows/386 — $(BIN_DIR)/twixp-check.exe"

# Финальная сборка — тем самым GO_XP (Go 1.10.8), которым будет
# собираться реальный XP-бинарник. -H windowsgui обязателен: без него
# получится консольный субсистемный exe, и Windows откроет чёрное окно
# консоли позади GUI. -s -w убирает таблицу символов и DWARF-отладочные
# данные: бинарник меньше примерно на 40% (10,7 → 6,5 МБ), а имена функций
# и строки в трассировке паники сохраняются (они берутся из pclntab, не из
# DWARF).
#
# Комментарии нельзя вставлять внутрь рецепта между строками, склеенными
# обратным слэшем: комментарий обрывает команду, и сборка запустится не в
# том каталоге.
build: deps
	@test -f config.go || { \
		echo "Нет config.go — скопируйте config.go.example в config.go и впишите свой Twitch Client ID."; \
		exit 1; \
	}
	@command -v $(GO_XP) >/dev/null 2>&1 || { \
		echo "Не найден $(GO_XP) в PATH."; \
		echo "Финальная сборка под XP требует настоящий Go 1.10.8:"; \
		echo "  go install golang.org/dl/go1.10.8@latest && go1.10.8 download"; \
		echo "Для быстрой проверки без него: make check"; \
		exit 1; \
	}
	@mkdir -p $(BIN_DIR)
	cd $(GOPATH_XP)/src/twixp && \
	GOPATH=$(GOPATH_XP) GO111MODULE=off GOOS=windows GOARCH=386 \
		$(GO_XP) build -ldflags="-H windowsgui -s -w" -o $(CURDIR)/$(BIN_DIR)/twixp.exe .
	@echo "Готово: $(BIN_DIR)/twixp.exe"