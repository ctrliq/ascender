# Infisical, for the infisical and infisical_oidc credential plugins
# (README.md in this directory). Included by tools/Makefile.

INFISICAL_DIR     := $(TOOLS_DIR)/infisical
INFISICAL_COMPOSE  = $(COMPOSE_BIN) -f '$(INFISICAL_DIR)/compose.yml'
# Where this host reaches Infisical: the address it is published on
# (INFISICAL_BIND), or localhost when that is every address or the loopback
# one. An IPv6 address goes in brackets.
INFISICAL_HOST = $(if $(filter-out 0.0.0.0 :: 127.0.0.1 ::1,$(strip $(INFISICAL_BIND))),$(strip $(INFISICAL_BIND)),localhost)
INFISICAL_URL ?= http://$(if $(findstring :,$(INFISICAL_HOST)),[$(INFISICAL_HOST)],$(INFISICAL_HOST)):$(or $(INFISICAL_PORT),8089)
# Where this host reaches Ascender, whose issuer the seed binds the OIDC
# identity to.
INFISICAL_ASCENDER_URL ?= http://localhost:8070

##@ Infisical (infisical/: the infisical and infisical_oidc credential plugins)

.PHONY: infisical-start
infisical-start: require-network ## Start Infisical (http://infisical:8080 from the containers, INFISICAL_URL from here)
	$(INFISICAL_COMPOSE) up -d

.PHONY: infisical-stop
infisical-stop: ## Stop and remove the Infisical containers (its database volume is kept)
	$(INFISICAL_COMPOSE) down

.PHONY: infisical-reset
infisical-reset: ## Stop Infisical and delete its volume: a new instance on the next start
	$(INFISICAL_COMPOSE) down -v
	rm -f '$(INFISICAL_DIR)/.bootstrap.json'

.PHONY: infisical-logs
infisical-logs: ## Follow Infisical's logs
	$(INFISICAL_COMPOSE) logs -f

.PHONY: infisical-seed
infisical-seed: ## Make the admin, a project with secrets and the identities, and print what goes in the credentials
	python3 -I '$(INFISICAL_DIR)/seed.py' --url '$(INFISICAL_URL)' --ascender-url '$(INFISICAL_ASCENDER_URL)' $(SEED_ARGS)
