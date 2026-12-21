# Ascent: build, start and stop the game and its infrastructure.
#
#   make up        Postgres, NATS and Vault, then the game with 600 bots in the background
#   make down      stop the game, then the infrastructure (data is kept)
#   make help      every target
#
# Settings come from crash.yaml; the variables below override a few of them,
# e.g. `make up BOTS=200 ADDR=127.0.0.1:9000`.

SHELL         := /bin/bash
.DEFAULT_GOAL := help
export GOTOOLCHAIN ?= local

COMPOSE  ?= docker compose
RUN      := .run
BIN      := bin
PG       := postgres://crash:crash@127.0.0.1:5432
# The game (cmd/dev) and the separate-services stack each keep their own
# database: each has its own event stream, and a ledger's position is bound
# to one stream.
# Keep GAME_DB exactly as you first used it: cmd/dev finds its event stream
# by this string, and a different spelling of the same URL means a new
# stream, which the ledger then refuses.
GAME_DB  ?= $(PG)/crash
STACK_DB ?= $(PG)/crash_stack
NATS_URL ?= nats://127.0.0.1:4222
ADDR     ?= 127.0.0.1:8080
BOTS     ?= 600
ARGS     ?=
# What seals the hash-chain secret for `make up` and `make play`: local (a key
# cmd/dev keeps in ~/.cache/crashgame) or vault (the compose Vault).
# `make stack-up` always uses Vault.
KMS      ?= local
export VAULT_ADDR  ?= http://127.0.0.1:8200
export VAULT_TOKEN ?= dev-keeper-token

GO_SOURCES := $(shell find cmd internal -name '*.go' -o -name '*.sql') go.mod go.sum
# The built client is committed and embedded in bin/dev, so building the Go
# binaries never needs Node; `make web` rebuilds it.
WEB_BUILT  := $(shell find cmd/dev/web -type f)

## ------------------------------------------------------------------ everyday

.PHONY: up
up: infra-up build ## Start Postgres, NATS and Vault, then the game with bots, in the background
	@if [ "$(KMS)" = vault ]; then $(call wait_vault); fi
	$(call launch,game,$(BIN)/dev -db '$(GAME_DB)' -kms $(KMS) -addr $(ADDR) -nats-port -1 -bots $(BOTS) $(ARGS))
	@$(call wait_http,game)
	@echo "Play at http://$(ADDR)   (logs: make logs, stop: make down)"
	@$(MAKE) --no-print-directory admin

.PHONY: admin
admin: ## Print the house dashboard link of the running game
	@url=$$(grep -ho 'http://[^" ]*/admin#token=[0-9a-f]*' $(RUN)/game.log 2>/dev/null | tail -n 1); \
	if [ -n "$$url" ]; then echo "House dashboard: $$url"; \
	else echo "House dashboard: http://$(ADDR)/admin (sign in with admin.token / \$$CRASH_ADMIN_TOKEN)"; fi

.PHONY: down
down: stop infra-down ## Stop everything started here; data is kept

.PHONY: play
play: build ## Run the game with bots in the foreground (Ctrl-C stops it)
	@$(COMPOSE) up -d postgres $(if $(filter vault,$(KMS)),vault) >/dev/null && $(call wait_pg)
	@if [ "$(KMS)" = vault ]; then $(call wait_vault); fi
	$(BIN)/dev -db '$(GAME_DB)' -kms $(KMS) -addr $(ADDR) -nats-port -1 -bots $(BOTS) $(ARGS)

.PHONY: play-mem
play-mem: build ## Run the game with bots and no database (balances in memory)
	$(BIN)/dev -db '' -addr $(ADDR) -nats-port -1 -bots $(BOTS) $(ARGS)

.PHONY: stop
stop: ## Stop the game and the services started here; leave the infrastructure up
	@$(call stop_group,game gateway engine-a engine-b)
	@$(call stop_group,ledger keeper)

.PHONY: restart
restart: stop up ## Restart the game

.PHONY: status
status: ## Show what is running
	@for s in game ledger keeper engine-a engine-b gateway; do \
	  f=$(RUN)/$$s.pid; \
	  if [ -f $$f ] && kill -0 $$(cat $$f) 2>/dev/null; then printf '  %-9s running  pid %-7s log %s\n' $$s $$(cat $$f) $(RUN)/$$s.log; \
	  elif [ -f $$f ]; then printf '  %-9s exited   (see %s)\n' $$s $(RUN)/$$s.log; fi; \
	done
	@$(COMPOSE) ps --format 'table {{.Service}}\t{{.State}}\t{{.Ports}}'

.PHONY: logs
logs: ## Follow the logs of everything started here
	@ls $(RUN)/*.log >/dev/null 2>&1 || { echo "nothing has run yet"; exit 1; }
	tail -n 40 -F $(RUN)/*.log

## ------------------------------------------------------------------ separate services

.PHONY: stack-up
stack-up: infra-up build ## Run ledger, keeper (on Vault), two engines (leader + standby) and a gateway as separate processes
	@$(COMPOSE) exec -T postgres psql -U crash -d crash -tAc "SELECT 1 FROM pg_database WHERE datname = 'crash_stack'" | grep -q 1 \
	  || $(COMPOSE) exec -T postgres createdb -U crash crash_stack
	@$(call wait_vault)
	$(call launch,ledger,$(BIN)/ledger -nats $(NATS_URL) -db '$(STACK_DB)')
	$(call launch,keeper,$(BIN)/keeper -nats $(NATS_URL) -db '$(STACK_DB)' -kms vault)
	$(call launch,engine-a,$(BIN)/engined -nats $(NATS_URL) -db '$(STACK_DB)')
	$(call launch,engine-b,$(BIN)/engined -nats $(NATS_URL) -db '$(STACK_DB)')
	$(call launch,gateway,$(BIN)/gateway -nats $(NATS_URL) -addr $(ADDR) -dev-auth -web cmd/dev/web)
	@$(call wait_http,gateway)
	@echo "Play at http://$(ADDR) (no bots in this mode; stop: make stack-down)"
	@if [ -n "$$CRASH_ADMIN_TOKEN" ]; then echo "House dashboard: http://$(ADDR)/admin (sign in with \$$CRASH_ADMIN_TOKEN)"; \
	else echo "House dashboard off: export CRASH_ADMIN_TOKEN=... before make stack-up to serve it"; fi

.PHONY: stack-down
stack-down: stop ## Stop the separate services (alias of stop)

## ------------------------------------------------------------------ infrastructure

.PHONY: infra-up
infra-up: ## Start Postgres, NATS and Vault (docker compose)
	@$(COMPOSE) up -d
	@$(call wait_pg)

.PHONY: infra-down
infra-down: ## Stop Postgres, NATS and Vault; their volumes are kept
	$(COMPOSE) down

.PHONY: infra-reset
infra-reset: ## DELETE all balances, events and seal keys: compose volumes (Vault's too) and ~/.cache/crashgame
	@read -p "This deletes every balance, bet, event and seal key. Type 'reset' to go on: " a && [ "$$a" = reset ]
	@$(MAKE) --no-print-directory stop
	$(COMPOSE) down -v
	rm -rf "$${XDG_CACHE_HOME:-$$HOME/.cache}/crashgame"

.PHONY: psql
psql: ## Open psql on the game's database
	$(COMPOSE) exec postgres psql -U crash -d crash

## ------------------------------------------------------------------ build and test

.PHONY: build
build: $(BIN)/.built ## Build every binary into bin/

$(BIN)/.built: $(GO_SOURCES) $(WEB_BUILT)
	@mkdir -p $(BIN)
	go build -o $(BIN)/ ./cmd/...
	@touch $@

.PHONY: web
web: web/node_modules/.package-lock.json ## Build the browser client into cmd/dev/web (needs Node)
	cd web && npm run build

web/node_modules/.package-lock.json: web/package-lock.json
	cd web && npm ci

.PHONY: web-dev
web-dev: web/node_modules/.package-lock.json ## Client with hot reload on :5173; run `make up` or `make play` too
	cd web && CRASH_GATEWAY=$(ADDR) npm run dev

.PHONY: test
test: ## Go tests (CRASH_TEST_DATABASE_URL and CRASH_TEST_VAULT_ADDR add the Postgres and Vault ones) and the client type check
	go test -race ./...
	@if [ -d web/node_modules ]; then cd web && npm run typecheck; fi

.PHONY: config
config: ## Print the effective configuration
	@go run ./cmd/dev -print-config

.PHONY: clean
clean: ## Remove built binaries and logs (not data)
	rm -rf $(BIN) $(RUN)

.PHONY: help
help: ## List the targets
	@awk 'BEGIN {FS = ":.*?## "} /^## ---/ {printf "\n"} /^[a-zA-Z_-]+:.*?## / {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@echo

## ------------------------------------------------------------------ helpers

# launch NAME, COMMAND: start COMMAND in the background unless NAME runs.
define launch
	@mkdir -p $(RUN)
	@if [ -f $(RUN)/$(1).pid ] && kill -0 $$(cat $(RUN)/$(1).pid) 2>/dev/null; then \
	  echo "$(1) is already running (pid $$(cat $(RUN)/$(1).pid))"; \
	else \
	  nohup $(2) > $(RUN)/$(1).log 2>&1 & echo $$! > $(RUN)/$(1).pid; \
	  echo "started $(1): pid $$!, log $(RUN)/$(1).log"; \
	fi
endef

# stop_group NAMES: SIGTERM each, then wait up to 30s. An engine finishes its
# running round before it exits; past the wait it is killed.
define stop_group
	for s in $(1); do f=$(RUN)/$$s.pid; [ -f $$f ] || continue; p=$$(cat $$f); \
	  if kill -0 $$p 2>/dev/null; then kill -TERM $$p && echo "stopping $$s (pid $$p)"; else rm -f $$f; fi; \
	done; \
	for s in $(1); do f=$(RUN)/$$s.pid; [ -f $$f ] || continue; p=$$(cat $$f); \
	  for i in $$(seq 60); do kill -0 $$p 2>/dev/null || break; sleep 0.5; done; \
	  if kill -0 $$p 2>/dev/null; then echo "$$s did not stop in 30s; killing it"; kill -KILL $$p; fi; \
	  rm -f $$f; \
	done
endef

define wait_vault
	for i in $$(seq 60); do $(COMPOSE) exec -T vault test -f /tmp/ready 2>/dev/null && exit 0; sleep 0.5; done; \
	echo "Vault did not become ready; last log lines:"; $(COMPOSE) logs --tail 20 vault; exit 1
endef

define wait_pg
	for i in $$(seq 60); do $(COMPOSE) exec -T postgres pg_isready -q -U crash && exit 0; sleep 0.5; done; \
	echo "Postgres did not become ready"; exit 1
endef

# wait_http NAME: wait for /healthz on ADDR, or show NAME's log and fail.
define wait_http
	for i in $$(seq 60); do curl -fs http://$(ADDR)/healthz >/dev/null && exit 0; \
	  kill -0 $$(cat $(RUN)/$(1).pid) 2>/dev/null || break; sleep 0.5; done; \
	echo "$(1) did not come up; last log lines:"; tail -n 20 $(RUN)/$(1).log; exit 1
endef
