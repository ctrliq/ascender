# A Bitwarden Secrets Manager emulator, for the bitwarden_sm credential
# plugin (README.md in this directory). Included by tools/Makefile.

BITWARDEN_DIR     := $(TOOLS_DIR)/bitwarden
BITWARDEN_COMPOSE  = $(COMPOSE_BIN) -f '$(BITWARDEN_DIR)/compose.yml'
# Where this host reaches the emulator: the address it is published on
# (BITWARDEN_BIND), or localhost when that is every address or the loopback
# one. An IPv6 address goes in brackets.
BITWARDEN_HOST = $(if $(filter-out 0.0.0.0 :: 127.0.0.1 ::1,$(strip $(BITWARDEN_BIND))),$(strip $(BITWARDEN_BIND)),localhost)
BITWARDEN_URL ?= http://$(if $(findstring :,$(BITWARDEN_HOST)),[$(BITWARDEN_HOST)],$(BITWARDEN_HOST)):$(or $(BITWARDEN_PORT),8085)

##@ Bitwarden (bitwarden/: the bitwarden_sm credential plugin)

.PHONY: bitwarden-start
bitwarden-start: require-network ## Build and start the Secrets Manager emulator (http://bitwarden:8080 from the containers)
	$(BITWARDEN_COMPOSE) up -d --build

.PHONY: bitwarden-stop
bitwarden-stop: ## Stop and remove the emulator (its secrets volume is kept)
	$(BITWARDEN_COMPOSE) down

.PHONY: bitwarden-reset
bitwarden-reset: ## Stop the emulator and delete its volume: a new access token and secrets on the next start
	$(BITWARDEN_COMPOSE) down -v

.PHONY: bitwarden-logs
bitwarden-logs: ## Follow the emulator's log of requests
	$(BITWARDEN_COMPOSE) logs -f

.PHONY: bitwarden-info
bitwarden-info: ## Show the access token and every secret (ID, key, value, note)
	@curl -fsS '$(BITWARDEN_URL)/emulator/' | python3 -I -m json.tool

.PHONY: bitwarden-secret
bitwarden-secret: ## Add a secret: KEY=name VALUE=text [NOTE=text]; prints its ID
	@# The values are read from the environment (make exports the variables
	@# of its command line), so no quoting can break them.
	@test -n "$$KEY" || { echo 'usage: make bitwarden-secret KEY=name VALUE=text [NOTE=text]' >&2; exit 1; }
	@python3 -I -c 'import json, os; print(json.dumps({k.lower(): os.environ.get(k, "") for k in ("KEY", "VALUE", "NOTE")}))' \
		| curl -fsS -X POST -H 'Content-Type: application/json' --data-binary @- '$(BITWARDEN_URL)/emulator/secrets' && echo
