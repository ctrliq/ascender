# 1Password Connect, for the onepassword_connect credential plugin
# (README.md in this directory): an emulator, or a real Connect server for a
# 1Password account. Included by tools/Makefile.

ONEPASSWORD_DIR             := $(TOOLS_DIR)/onepassword
ONEPASSWORD_COMPOSE          = $(COMPOSE_BIN) -f '$(ONEPASSWORD_DIR)/compose.yml'
ONEPASSWORD_CONNECT_COMPOSE  = $(COMPOSE_BIN) -f '$(ONEPASSWORD_DIR)/compose.connect.yml'
# The real Connect server's credentials file.
OP_CREDENTIALS_FILE ?= $(ONEPASSWORD_DIR)/1password-credentials.json
# Where this host reaches the emulator: the address it is published on
# (ONEPASSWORD_BIND), or localhost when that is every address or the
# loopback one. An IPv6 address goes in brackets.
ONEPASSWORD_HOST = $(if $(filter-out 0.0.0.0 :: 127.0.0.1 ::1,$(strip $(ONEPASSWORD_BIND))),$(strip $(ONEPASSWORD_BIND)),localhost)
ONEPASSWORD_URL ?= http://$(if $(findstring :,$(ONEPASSWORD_HOST)),[$(ONEPASSWORD_HOST)],$(ONEPASSWORD_HOST)):$(or $(ONEPASSWORD_PORT),8086)

##@ 1Password (onepassword/: the onepassword_connect credential plugin)

.PHONY: onepassword-start
onepassword-start: require-network ## Build and start the Connect emulator (http://onepassword:8080 from the containers)
	$(ONEPASSWORD_COMPOSE) up -d --build

.PHONY: onepassword-stop
onepassword-stop: ## Stop and remove the emulator (its items volume is kept)
	$(ONEPASSWORD_COMPOSE) down

.PHONY: onepassword-reset
onepassword-reset: ## Stop the emulator and delete its volume: a new token and items on the next start
	$(ONEPASSWORD_COMPOSE) down -v

.PHONY: onepassword-logs
onepassword-logs: ## Follow the emulator's log of requests
	$(ONEPASSWORD_COMPOSE) logs -f

.PHONY: onepassword-info
onepassword-info: ## Show the emulator's access token, vaults and items (IDs, fields, values)
	@curl -fsS '$(ONEPASSWORD_URL)/emulator/' | python3 -I -m json.tool

.PHONY: onepassword-item
onepassword-item: ## Add a Login item to the emulator: TITLE=t [VAULT=v USERNAME=u PASSWORD=p NOTES=n]; prints its ID
	@# The values are read from the environment (make exports the variables
	@# of its command line), so no quoting can break them.
	@test -n "$$TITLE" || { echo 'usage: make onepassword-item TITLE=title [VAULT=name USERNAME=u PASSWORD=p NOTES=text]' >&2; exit 1; }
	@python3 -I -c 'import json, os; print(json.dumps({k.lower(): os.environ.get(k, "") for k in ("VAULT", "TITLE", "USERNAME", "PASSWORD", "NOTES")}))' \
		| curl -fsS -X POST -H 'Content-Type: application/json' --data-binary @- '$(ONEPASSWORD_URL)/emulator/items' && echo

.PHONY: onepassword-connect-start
onepassword-connect-start: require-network ## Start a real Connect server from OP_CREDENTIALS_FILE (http://onepassword-connect:8080 from the containers)
	@test -f '$(OP_CREDENTIALS_FILE)' || { echo 'No $(OP_CREDENTIALS_FILE): save the 1password-credentials.json of your Connect server there, or set OP_CREDENTIALS_FILE' >&2; exit 1; }
	OP_SESSION="$$(base64 -w0 < '$(OP_CREDENTIALS_FILE)')" $(ONEPASSWORD_CONNECT_COMPOSE) up -d

.PHONY: onepassword-connect-stop
onepassword-connect-stop: ## Stop and remove the real Connect server (its synced data volume is kept)
	OP_SESSION=unused $(ONEPASSWORD_CONNECT_COMPOSE) down

.PHONY: onepassword-connect-logs
onepassword-connect-logs: ## Follow the real Connect server's logs
	OP_SESSION=unused $(ONEPASSWORD_CONNECT_COMPOSE) logs -f
