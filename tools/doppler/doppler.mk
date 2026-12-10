# A Doppler API emulator, for the doppler and doppler_service_token
# credential plugins (README.md in this directory). Included by
# tools/Makefile.

DOPPLER_DIR     := $(TOOLS_DIR)/doppler
DOPPLER_COMPOSE  = $(COMPOSE_BIN) -f '$(DOPPLER_DIR)/compose.yml'
# Where this host reaches the emulator: the address it is published on
# (DOPPLER_BIND), or localhost when that is every address or the loopback
# one. An IPv6 address goes in brackets.
DOPPLER_HOST = $(if $(filter-out 0.0.0.0 :: 127.0.0.1 ::1,$(strip $(DOPPLER_BIND))),$(strip $(DOPPLER_BIND)),localhost)
DOPPLER_URL ?= http://$(if $(findstring :,$(DOPPLER_HOST)),[$(DOPPLER_HOST)],$(DOPPLER_HOST)):$(or $(DOPPLER_PORT),8088)

##@ Doppler (doppler/: the doppler and doppler_service_token credential plugins)

.PHONY: doppler-start
doppler-start: require-network ## Build and start the Doppler API emulator (http://doppler:8080 from the containers)
	$(DOPPLER_COMPOSE) up -d --build

.PHONY: doppler-stop
doppler-stop: ## Stop and remove the emulator (its secrets volume is kept)
	$(DOPPLER_COMPOSE) down

.PHONY: doppler-reset
doppler-reset: ## Stop the emulator and delete its volume: new tokens and secrets on the next start
	$(DOPPLER_COMPOSE) down -v

.PHONY: doppler-logs
doppler-logs: ## Follow the emulator's log of requests
	$(DOPPLER_COMPOSE) logs -f

.PHONY: doppler-info
doppler-info: ## Show the tokens and every secret (project, config, name, value)
	@curl -fsS '$(DOPPLER_URL)/emulator/' | python3 -I -m json.tool

.PHONY: doppler-secret
# make expands a variable it exports, so VALUE='pa$$word' would lose $$w: keep
# the value as given.
doppler-secret: override export VALUE := $(value VALUE)
doppler-secret: ## Set a secret: PROJECT=example CONFIG=dev NAME=DB_PASSWORD VALUE=text
	@# The values are read from the environment (make exports the variables
	@# of its command line), so no quoting can break them.
	@test -n "$$PROJECT" -a -n "$$CONFIG" -a -n "$$NAME" || { echo 'usage: make doppler-secret PROJECT=example CONFIG=dev NAME=DB_PASSWORD VALUE=text' >&2; exit 1; }
	@python3 -I -c 'import json, os; print(json.dumps({k.lower(): os.environ.get(k, "") for k in ("PROJECT", "CONFIG", "NAME", "VALUE")}))' \
		| curl -fsS -X POST -H 'Content-Type: application/json' --data-binary @- '$(DOPPLER_URL)/emulator/secrets' && echo
