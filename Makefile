VERSION    := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS    := -ldflags "-X main.Version=$(VERSION) -X main.BuildTime=$(BUILD_TIME)"
BUILDFLAGS := -trimpath -buildvcs=false

SERVICE    := dansal
BINDIR     := /usr/bin
SYSCONFDIR := /etc/dansal
STATEDIR   := /var/lib/dansal
SYSTEMDDIR := /etc/systemd/system

.DEFAULT_GOAL := build

.PHONY: build build-dansal build-dansal_web build-dansal_admin build-dansal_webmin build-dansal_doc \
        run fmt vet vulncheck bench stress k6-install test-deps e2e-up e2e-down e2e-status e2e-run e2e-test e2e-smoke e2e-smoke-ladybird clean install install-web install-webmin install-doc install-units setup-instance \
        update check-config deb deploy-nginx deploy-nginx-webmin deploy-nginx-doc deploy-nginx-default deploy-nginx-quic install-nginx-brotli deploy-fail2ban deploy-logrotate deploy-full \
        wp-zip deploy-wp rollback list

# ROLLBACK_VERSION only takes VERSION into account when it was actually passed
# on the command line (e.g. `make rollback INSTANCE=dev VERSION=v1.2.3`) — the
# unconditional git-describe default above must NOT be treated as a rollback target.
ifeq ($(origin VERSION),command line)
ROLLBACK_VERSION := $(VERSION)
else
ROLLBACK_VERSION :=
endif

# build compiles all 5 binaries in a single `go build` invocation rather than
# `make -j5 build-<name>`: 5 independent go build processes each spin up their
# own GOMAXPROCS-sized compiler worker pool, so `-j5` on a 4-core box means up
# to ~20-way oversubscription — on a memory-constrained machine that's enough
# to thrash into swap and turn a few-second build into minutes. One `go build`
# with all 5 packages listed shares a single build graph (and worker pool)
# across them instead, which is both lighter and faster (it also dedupes
# compiling the packages they share, instead of doing that work 5 times).
build:
	go build $(LDFLAGS) $(BUILDFLAGS) -o ./ ./cmd/dansal ./cmd/dansal_web ./cmd/dansal_admin ./cmd/dansal_webmin ./cmd/dansal_doc

build-dansal:
	go build $(LDFLAGS) $(BUILDFLAGS) -o dansal ./cmd/dansal

build-dansal_web:
	go build $(LDFLAGS) $(BUILDFLAGS) -o dansal_web ./cmd/dansal_web

build-dansal_admin:
	go build $(LDFLAGS) $(BUILDFLAGS) -o dansal_admin ./cmd/dansal_admin

build-dansal_webmin:
	go build $(LDFLAGS) $(BUILDFLAGS) -o dansal_webmin ./cmd/dansal_webmin

build-dansal_doc:
	go build $(LDFLAGS) $(BUILDFLAGS) -o dansal_doc ./cmd/dansal_doc

fmt:
	go fmt ./...

vet:
	go vet ./...

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

# bench (#1543) runs only the cmd/dansal package's testing.B benchmarks —
# the import/dedup/insert hot paths that have no other regression guard.
# -bench=. is what actually selects benchmarks; a plain `go test` (CI, this
# Makefile's other targets) never runs them. Not wired into any CI gate:
# benchmark noise isn't a pass/fail signal, just a number to compare by eye
# (or feed into benchstat) across commits.
bench:
	go test -bench=. -benchmem ./cmd/dansal/

# k6 is pinned and built into GOPATH/bin, so `make stress` and `make test-deps`
# need no system package and no network beyond the Go module proxy (#1544).
K6_VERSION := v1.8.2
# Derived from the environment, not from `go env`: a parse-time `go env` runs on
# every make call, and under sudo it can fetch a Go toolchain (go.mod pins one).
K6_BIN     := $(or $(GOBIN),$(or $(GOPATH),$(HOME)/go)/bin)/k6

$(K6_BIN):
	go install go.k6.io/k6@$(K6_VERSION)

k6-install: $(K6_BIN)

# stress (#1544) runs the k6 HTTP load tests in stress/ against a running
# scratch instance. It isn't part of CI: the write script creates real events,
# so it is never pointed at dev or prod by default. See stress/README.md.
stress: $(K6_BIN)
	@test -n "$(STRESS_BASE_URL)" || (echo "set STRESS_BASE_URL, e.g. make stress STRESS_BASE_URL=http://127.0.0.1:18000" && exit 1)
	STRESS_BASE_URL="$(STRESS_BASE_URL)" STRESS_ALLOW_REMOTE="$(STRESS_ALLOW_REMOTE)" STRESS_INTERNAL_SECRET="$(STRESS_INTERNAL_SECRET)" $(K6_BIN) run stress/read.js
	STRESS_BASE_URL="$(STRESS_BASE_URL)" STRESS_ALLOW_REMOTE="$(STRESS_ALLOW_REMOTE)" STRESS_INTERNAL_SECRET="$(STRESS_INTERNAL_SECRET)" STRESS_TOKEN="$(STRESS_TOKEN)" $(K6_BIN) run stress/write.js

# Everything the e2e suite and the k6 scripts need on this machine: npm
# packages and the Playwright browser (with its OS libraries, which
# `--with-deps` installs via apt and so asks for sudo), plus k6.
test-deps: e2e-install $(K6_BIN)

# E2E stack. `e2e-up` runs the API, web and webmin binaries from `make build`
# on ports 18000/18080/18090 as the current user, with no sudo: configs and
# data are generated under e2e/.run/ (see scripts/e2e-stack.sh). CI does the
# same with sudo against /etc and /var/lib; this is the local equivalent.
e2e-up:
	scripts/e2e-stack.sh up

e2e-down:
	scripts/e2e-stack.sh down

e2e-status:
	scripts/e2e-stack.sh status

# e2e-run runs Playwright against an already-running stack. Variables:
#   E2E_PROJECT  desktop | mobile | firefox | webkit | webkit-iphone, several
#                space-separated, or all (default all)
#   E2E_SPEC     spec path or glob, e.g. tests/journeys/checkin.spec.ts
#   E2E_GREP     only tests whose title matches this pattern
E2E_PROJECT ?= all
E2E_DATA    := $(CURDIR)/e2e/.run/data
E2E_ENV     := BASE_URL=http://127.0.0.1:18080 API_URL=http://127.0.0.1:18000 \
	WEBMIN_URL=http://127.0.0.1:18090 ADMIN_SOCKET=$(E2E_DATA)/dansal.sock \
	ADMIN_NO_SUDO=1 ADMIN_CLI=$(CURDIR)/dansal_admin WEB_DB_PATH=$(E2E_DATA)/web.db

e2e-run:
	cd e2e && $(E2E_ENV) npx playwright test \
		$(foreach p,$(filter-out all,$(E2E_PROJECT)),--project=$(p)) \
		$(E2E_SPEC) $(if $(E2E_GREP),--grep "$(E2E_GREP)")

# e2e-smoke runs the @smoke-tagged journeys on Chromium desktop plus the
# @public-smoke anonymous-visitor set on Firefox and WebKit (#1906) — the
# same set CI gates PRs on (see e2e/README.md).
E2E_OTHER_ENGINES := firefox webkit webkit-iphone
e2e-smoke:
	$(MAKE) e2e-up
	@status=0; \
	$(MAKE) e2e-run E2E_PROJECT=desktop E2E_GREP=@smoke || status=$$?; \
	$(MAKE) e2e-run E2E_PROJECT="$(E2E_OTHER_ENGINES)" E2E_GREP=@public-smoke || status=$$?; \
	$(MAKE) e2e-down; exit $$status

# e2e-smoke-ladybird walks the public pages in Ladybird through its own
# WebDriver server (e2e/ladybird/run.ts). Report-only: it never fails the
# build until Ladybird's WebDriver support is stable. Needs a Ladybird build
# and its WebDriver server running (see e2e/README.md); runs against an
# already-running stack (make e2e-up).
LADYBIRD_WEBDRIVER ?= http://127.0.0.1:4444
e2e-smoke-ladybird:
	cd e2e && BASE_URL=http://127.0.0.1:18080 LADYBIRD_WEBDRIVER=$(LADYBIRD_WEBDRIVER) npx tsx ladybird/run.ts

# e2e-test brings the stack up, runs the suite, and always stops the stack
# again, returning the test exit status.
e2e-test:
	$(MAKE) e2e-up
	@status=0; $(MAKE) e2e-run || status=$$?; $(MAKE) e2e-down; exit $$status

e2e-install:
	cd e2e && npm ci && npx playwright install --with-deps chromium firefox webkit

e2e: e2e-install
	$(MAKE) e2e-test E2E_PROJECT=all

e2e-desktop: e2e-install
	$(MAKE) e2e-test E2E_PROJECT=desktop

e2e-mobile: e2e-install
	$(MAKE) e2e-test E2E_PROJECT=mobile

e2e-a11y: e2e-install
	$(MAKE) e2e-test E2E_SPEC=tests/accessibility/


install: build
	@[ "$(shell id -u)" = "0" ] || { echo "install requires root"; exit 1; }
	# system user
	id -u $(SERVICE) >/dev/null 2>&1 || \
		adduser --system --group --no-create-home --home $(STATEDIR) \
		        --shell /usr/sbin/nologin $(SERVICE)
	# directories
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) $(SYSCONFDIR)
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) $(STATEDIR)
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) $(STATEDIR)/images
	# config — install only if not already present so local edits are preserved
	@if [ ! -f $(SYSCONFDIR)/config.yaml ]; then \
		install -m 640 -o root -g $(SERVICE) packaging/config.yaml $(SYSCONFDIR)/config.yaml; \
		echo "Installed $(SYSCONFDIR)/config.yaml"; \
	else \
		echo "$(SYSCONFDIR)/config.yaml already exists — not overwriting"; \
	fi
	# binaries
	install -m 755 dansal        $(BINDIR)/dansal
	install -m 755 dansal_admin  $(BINDIR)/dansal_admin
	# preflight helper
	install -d -m 755 /usr/lib/dansal
	install -m 755 packaging/dansal_preflight /usr/lib/dansal/dansal_preflight
	# systemd units
	$(MAKE) install-units
	# Ensure the database file is owned by the service user even if it was
	# previously created as root (e.g. during testing).
	touch $(STATEDIR)/calendar.db
	chown $(SERVICE):$(SERVICE) $(STATEDIR)/calendar.db
	chmod 640 $(STATEDIR)/calendar.db
	systemctl enable --now $(SERVICE)
	# fail2ban
	@if [ -d /etc/fail2ban ]; then \
		install -m 644 deploy/fail2ban/filter.d/dansal.conf /etc/fail2ban/filter.d/dansal.conf; \
		install -m 644 deploy/fail2ban/jail.d/dansal.conf   /etc/fail2ban/jail.d/dansal.conf; \
		systemctl reload fail2ban 2>/dev/null || true; \
		echo "Installed fail2ban filter and jail"; \
	else \
		echo "fail2ban not found — skipping (templates in deploy/fail2ban/)"; \
	fi

install-web: build-dansal_web
	@[ "$(shell id -u)" = "0" ] || { echo "install-web requires root"; exit 1; }
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) /var/lib/dansal-web
	@if [ ! -f $(SYSCONFDIR)/web.yaml ]; then \
		install -m 640 -o root -g $(SERVICE) packaging/web.yaml $(SYSCONFDIR)/web.yaml; \
		echo "Installed $(SYSCONFDIR)/web.yaml — edit domain and dansal_url before starting"; \
	else \
		echo "$(SYSCONFDIR)/web.yaml already exists — not overwriting"; \
	fi
	install -m 755 dansal_web $(BINDIR)/dansal-web
	$(MAKE) install-units
	systemctl enable --now dansal-web.service

install-webmin: build-dansal_webmin
	@[ "$(shell id -u)" = "0" ] || { echo "install-webmin requires root"; exit 1; }
	@if [ ! -f $(SYSCONFDIR)/webmin.yaml ]; then \
		install -m 640 -o root -g $(SERVICE) packaging/webmin.yaml $(SYSCONFDIR)/webmin.yaml; \
		echo "Installed $(SYSCONFDIR)/webmin.yaml — set session_secret before starting"; \
	else \
		echo "$(SYSCONFDIR)/webmin.yaml already exists — not overwriting"; \
	fi
	install -m 755 dansal_webmin $(BINDIR)/dansal-webmin
	install -m 644 deploy/systemd/dansal-webmin.service $(SYSTEMDDIR)/dansal-webmin.service
	systemctl daemon-reload
	systemctl enable dansal-webmin.service

install-doc: build-dansal_doc
	@[ "$(shell id -u)" = "0" ] || { echo "install-doc requires root"; exit 1; }
	install -d -m 755 /usr/share/dansal/wiki
	install -m 644 wiki/*.md /usr/share/dansal/wiki/
	cp -r wiki/images /usr/share/dansal/wiki/
	@if [ ! -f $(SYSCONFDIR)/doc.yaml ]; then \
		install -m 640 -o root -g $(SERVICE) packaging/doc.yaml $(SYSCONFDIR)/doc.yaml; \
		echo "Installed $(SYSCONFDIR)/doc.yaml — edit domain before starting"; \
	else \
		echo "$(SYSCONFDIR)/doc.yaml already exists — not overwriting"; \
	fi
	install -m 755 dansal_doc $(BINDIR)/dansal-doc
	$(MAKE) install-units
	systemctl enable dansal-doc.service

install-units:
	@[ "$(shell id -u)" = "0" ] || { echo "install-units requires root"; exit 1; }
	# Legacy non-template units (installed for reference; not enabled automatically)
	install -m 644 deploy/systemd/dansal.service           $(SYSTEMDDIR)/dansal.service
	install -m 644 deploy/systemd/dansal-web.service       $(SYSTEMDDIR)/dansal-web.service
	install -m 644 deploy/systemd/dansal-doc.service       $(SYSTEMDDIR)/dansal-doc.service
	install -m 644 deploy/systemd/dansal-fetch.service     $(SYSTEMDDIR)/dansal-fetch.service
	install -m 644 deploy/systemd/dansal-fetch.timer       $(SYSTEMDDIR)/dansal-fetch.timer
	install -m 644 deploy/systemd/dansal-backup.service    $(SYSTEMDDIR)/dansal-backup.service
	install -m 644 deploy/systemd/dansal-backup.timer      $(SYSTEMDDIR)/dansal-backup.timer
	install -m 644 deploy/systemd/dansal-vacuum.service    $(SYSTEMDDIR)/dansal-vacuum.service
	install -m 644 deploy/systemd/dansal-vacuum.timer      $(SYSTEMDDIR)/dansal-vacuum.timer
	install -m 644 deploy/systemd/dansal-prune-images.service  $(SYSTEMDDIR)/dansal-prune-images.service
	install -m 644 deploy/systemd/dansal-prune-images.timer    $(SYSTEMDDIR)/dansal-prune-images.timer
	install -m 644 deploy/systemd/dansal-mailcheck.service     $(SYSTEMDDIR)/dansal-mailcheck.service
	install -m 644 deploy/systemd/dansal-mailcheck.timer       $(SYSTEMDDIR)/dansal-mailcheck.timer
	# Instance template units
	install -m 644 deploy/systemd/dansal@.service              $(SYSTEMDDIR)/dansal@.service
	install -m 644 deploy/systemd/dansal-web@.service          $(SYSTEMDDIR)/dansal-web@.service
	install -m 644 deploy/systemd/dansal-webmin@.service       $(SYSTEMDDIR)/dansal-webmin@.service
	install -m 644 deploy/systemd/dansal-doc@.service          $(SYSTEMDDIR)/dansal-doc@.service
	install -m 644 deploy/systemd/dansal-fetch@.service        $(SYSTEMDDIR)/dansal-fetch@.service
	install -m 644 deploy/systemd/dansal-fetch@.timer          $(SYSTEMDDIR)/dansal-fetch@.timer
	install -m 644 deploy/systemd/dansal-backup@.service       $(SYSTEMDDIR)/dansal-backup@.service
	install -m 644 deploy/systemd/dansal-backup@.timer         $(SYSTEMDDIR)/dansal-backup@.timer
	install -m 644 deploy/systemd/dansal-vacuum@.service       $(SYSTEMDDIR)/dansal-vacuum@.service
	install -m 644 deploy/systemd/dansal-vacuum@.timer         $(SYSTEMDDIR)/dansal-vacuum@.timer
	install -m 644 deploy/systemd/dansal-prune-images@.service $(SYSTEMDDIR)/dansal-prune-images@.service
	install -m 644 deploy/systemd/dansal-prune-images@.timer   $(SYSTEMDDIR)/dansal-prune-images@.timer
	install -m 644 deploy/systemd/dansal-mailcheck@.service    $(SYSTEMDDIR)/dansal-mailcheck@.service
	install -m 644 deploy/systemd/dansal-mailcheck@.timer      $(SYSTEMDDIR)/dansal-mailcheck@.timer
	install -m 644 deploy/systemd/dansal-crl@.service          $(SYSTEMDDIR)/dansal-crl@.service
	install -m 644 deploy/systemd/dansal-crl@.timer            $(SYSTEMDDIR)/dansal-crl@.timer
	install -m 644 deploy/systemd/dansal-crl-reload@.service   $(SYSTEMDDIR)/dansal-crl-reload@.service
	install -m 644 deploy/systemd/dansal-crl-reload@.path      $(SYSTEMDDIR)/dansal-crl-reload@.path
	systemctl daemon-reload

update: build install-units
	@[ "$(shell id -u)" = "0" ] || { echo "update requires root"; exit 1; }
	install -m 755 dansal        $(BINDIR)/dansal
	install -m 755 dansal_admin  $(BINDIR)/dansal_admin
	install -m 755 dansal_web    $(BINDIR)/dansal-web
	install -m 755 dansal_doc    $(BINDIR)/dansal-doc
	systemctl restart $(SERVICE)
	systemctl try-restart dansal-web.service || true
	systemctl try-restart dansal-doc.service || true
	@$(MAKE) --no-print-directory check-config

check-config:
	@packaging/check-config packaging/config.yaml $(SYSCONFDIR)/config.yaml
	@packaging/check-config packaging/web.yaml    $(SYSCONFDIR)/web.yaml
	@packaging/check-config packaging/doc.yaml    $(SYSCONFDIR)/doc.yaml

# deploy: install versioned pre-built binaries and restart a specific instance.
# Binaries are installed as /usr/lib/dansal/<instance>/bin/<name>.<version> and
# symlinked from the plain name; calendar.db and the config yamls are snapshotted
# under the same version tag before restart. Keeps the last 5 versions of each —
# see scripts/deploy-instance. Use 'make rollback'/'make list' to undo/inspect.
# Usage: sudo make deploy INSTANCE=dev   (or prod, nl, ...)
# Run as root after 'make build' as a regular user.
deploy: install-units
	@[ "$(shell id -u)" = "0" ] || { echo "deploy requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make deploy INSTANCE=dev)
endif
	install -d -m 755 /usr/share/dansal/wiki
	install -m 644 wiki/*.md /usr/share/dansal/wiki/
	cp -r wiki/images /usr/share/dansal/wiki/
	install -m 755 packaging/dansal_preflight /usr/lib/dansal/dansal_preflight
	scripts/deploy-instance deploy $(INSTANCE) $(VERSION) $(CURDIR)

# rollback: repoint an instance's binaries/DB/config at a previously deployed
# version (defaults to the one before the currently active version).
# Usage: sudo make rollback INSTANCE=dev [VERSION=v1.2.3-4-gabcdef]
rollback:
	@[ "$(shell id -u)" = "0" ] || { echo "rollback requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make rollback INSTANCE=dev)
endif
	scripts/deploy-instance rollback $(INSTANCE) $(ROLLBACK_VERSION)

# list: show the deployed versions available to roll back to for an instance.
# Usage: sudo make list INSTANCE=dev
list:
	@[ "$(shell id -u)" = "0" ] || { echo "list requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make list INSTANCE=dev)
endif
	@scripts/deploy-instance list $(INSTANCE)

# setup-instance: create directories, install template configs, enable units for a new instance.
# Idempotent — safe to re-run.  Does NOT start services (edit configs first).
# Usage: sudo make setup-instance INSTANCE=prod
setup-instance:
	@$(MAKE) generate-robots || true

	@[ "$(shell id -u)" = "0" ] || { echo "setup-instance requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make setup-instance INSTANCE=prod)
endif
	# system user (may not exist yet if `make install` was never run)
	id -u $(SERVICE) >/dev/null 2>&1 || \
		adduser --system --group --no-create-home --home $(STATEDIR) \
		        --shell /usr/sbin/nologin $(SERVICE)
	$(MAKE) install-units
	# Allow dansal to submit mail via sendmail (needs postdrop group for maildrop write access)
	getent group postdrop >/dev/null && usermod -aG postdrop $(SERVICE) || true
	# Allow dansal to read /var/log/mail.log (needed by dansal-mailcheck@)
	getent group adm >/dev/null && usermod -aG adm $(SERVICE) || true
	# Binary directory for this instance
	install -d -m 755 /usr/lib/dansal/$(INSTANCE)
	# Config directory (770: group-writable so dansal-webmin can save configs)
	install -d -m 770 -o root -g $(SERVICE) $(SYSCONFDIR)/$(INSTANCE)
	# State directories
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) $(STATEDIR)/$(INSTANCE)
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) $(STATEDIR)/$(INSTANCE)/images
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) $(STATEDIR)/$(INSTANCE)/backups
	install -d -m 750 -o $(SERVICE) -g $(SERVICE) /var/lib/dansal-web/$(INSTANCE)
	install -d -m 755 /usr/share/dansal/wiki
	install -m 644 wiki/*.md /usr/share/dansal/wiki/
	cp -r wiki/images /usr/share/dansal/wiki/
	# Host-wide journald retention (#1481, compliance G7): all dansal units
	# log to journald only, no app log files, so this is the app-log
	# equivalent of deploy-logrotate. Not per-instance -- a single shared
	# drop-in, safe to re-install across multiple instances on one host.
	install -d -m 755 /etc/systemd/journald.conf.d
	install -m 644 deploy/journald/dansal.conf /etc/systemd/journald.conf.d/dansal.conf
	systemctl restart systemd-journald 2>/dev/null || true
	# Template configs — installed only if not already present (or empty from a failed prior run)
	@if [ ! -s $(SYSCONFDIR)/$(INSTANCE)/config.yaml ]; then \
		sed \
		    -e 's|/var/lib/dansal/dansal.sock|/var/lib/dansal/$(INSTANCE)/dansal.sock|' \
		    -e 's|/var/lib/dansal/calendar.db|/var/lib/dansal/$(INSTANCE)/calendar.db|' \
		    -e 's|/var/lib/dansal/images|/var/lib/dansal/$(INSTANCE)/images|' \
		    -e 's|/var/lib/dansal/backups|/var/lib/dansal/$(INSTANCE)/backups|' \
		    -e 's|/etc/dansal/backup.key|/etc/dansal/$(INSTANCE)/backup.key|' \
		    packaging/config.yaml > $(SYSCONFDIR)/$(INSTANCE)/config.yaml; \
		chown root:$(SERVICE) $(SYSCONFDIR)/$(INSTANCE)/config.yaml; \
		chmod 660 $(SYSCONFDIR)/$(INSTANCE)/config.yaml; \
		echo "Created $(SYSCONFDIR)/$(INSTANCE)/config.yaml — set port, base_url, smtp, etc."; \
	else \
		echo "$(SYSCONFDIR)/$(INSTANCE)/config.yaml already exists — not overwriting"; \
	fi
	# #1492 (compliance G13): random backup encryption key, generated once
	# per instance. Lives in SYSCONFDIR, never in backup_dir, so a copy of
	# the backups alone is never enough to decrypt them. Readable only by
	# root and the service group (dansal_admin/dansal both run as $(SERVICE)).
	@if [ ! -s $(SYSCONFDIR)/$(INSTANCE)/backup.key ]; then \
		(umask 177; openssl rand -base64 32 > $(SYSCONFDIR)/$(INSTANCE)/backup.key); \
		chown root:$(SERVICE) $(SYSCONFDIR)/$(INSTANCE)/backup.key; \
		chmod 440 $(SYSCONFDIR)/$(INSTANCE)/backup.key; \
		echo "Generated $(SYSCONFDIR)/$(INSTANCE)/backup.key — back this up separately from the backup archives it protects, or restores become impossible."; \
	else \
		echo "$(SYSCONFDIR)/$(INSTANCE)/backup.key already exists — not overwriting"; \
	fi
	@if [ ! -s $(SYSCONFDIR)/$(INSTANCE)/web.yaml ]; then \
		sed \
		    -e 's|/var/lib/dansal-web/web.db|/var/lib/dansal-web/$(INSTANCE)/web.db|' \
		    -e 's|images_dir: /var/lib/dansal-web$$|images_dir: /var/lib/dansal-web/$(INSTANCE)|' \
		    packaging/web.yaml > $(SYSCONFDIR)/$(INSTANCE)/web.yaml; \
		chown root:$(SERVICE) $(SYSCONFDIR)/$(INSTANCE)/web.yaml; \
		chmod 660 $(SYSCONFDIR)/$(INSTANCE)/web.yaml; \
		echo "Created $(SYSCONFDIR)/$(INSTANCE)/web.yaml — set listen, domain, dansal_url."; \
	else \
		echo "$(SYSCONFDIR)/$(INSTANCE)/web.yaml already exists — not overwriting"; \
	fi
	@if [ ! -s $(SYSCONFDIR)/$(INSTANCE)/webmin.yaml ]; then \
		sed \
		    -e 's|admin_socket: "/var/lib/dansal/dansal.sock"|admin_socket: "/var/lib/dansal/$(INSTANCE)/dansal.sock"|' \
		    -e 's|web_db_path: "/var/lib/dansal-web/web.db"|web_db_path: "/var/lib/dansal-web/$(INSTANCE)/web.db"|' \
		    -e 's|instance: ""|instance: "$(INSTANCE)"|' \
		    packaging/webmin.yaml > $(SYSCONFDIR)/$(INSTANCE)/webmin.yaml; \
		chown root:$(SERVICE) $(SYSCONFDIR)/$(INSTANCE)/webmin.yaml; \
		chmod 660 $(SYSCONFDIR)/$(INSTANCE)/webmin.yaml; \
		echo "Created $(SYSCONFDIR)/$(INSTANCE)/webmin.yaml — set listen, session_secret."; \
	else \
		echo "$(SYSCONFDIR)/$(INSTANCE)/webmin.yaml already exists — not overwriting"; \
	fi
	@if [ ! -s $(SYSCONFDIR)/$(INSTANCE)/doc.yaml ]; then \
		install -m 660 -o root -g $(SERVICE) packaging/doc.yaml $(SYSCONFDIR)/$(INSTANCE)/doc.yaml; \
		echo "Created $(SYSCONFDIR)/$(INSTANCE)/doc.yaml — set listen and domain."; \
	else \
		echo "$(SYSCONFDIR)/$(INSTANCE)/doc.yaml already exists — not overwriting"; \
	fi
	# Enable units (not started — configure first)
	systemctl enable dansal@$(INSTANCE) dansal-web@$(INSTANCE) dansal-webmin@$(INSTANCE) dansal-doc@$(INSTANCE)
	systemctl enable dansal-fetch@$(INSTANCE).timer dansal-backup@$(INSTANCE).timer \
	                 dansal-vacuum@$(INSTANCE).timer dansal-prune-images@$(INSTANCE).timer \
	                 dansal-mailcheck@$(INSTANCE).timer \
	                 dansal-crl@$(INSTANCE).timer dansal-crl-reload@$(INSTANCE).path
	@echo ""
	@echo "Instance '$(INSTANCE)' is set up.  Next steps:"
	@echo "  1. Edit $(SYSCONFDIR)/$(INSTANCE)/config.yaml  (port, base_url, smtp, …)"
	@echo "  2. Edit $(SYSCONFDIR)/$(INSTANCE)/web.yaml     (listen, domain, dansal_url)"
	@echo "  3. Edit $(SYSCONFDIR)/$(INSTANCE)/webmin.yaml  (listen, admin_socket, session_secret)"
	@echo "  4. Edit $(SYSCONFDIR)/$(INSTANCE)/doc.yaml     (listen, domain)"
	@echo "  5. sudo systemctl start dansal@$(INSTANCE) dansal-web@$(INSTANCE) dansal-webmin@$(INSTANCE) dansal-doc@$(INSTANCE)"
	@echo "  6. sudo systemctl start dansal-fetch@$(INSTANCE).timer dansal-backup@$(INSTANCE).timer"

# Build a .deb package. VERSION may be overridden by the CI pipeline
# (e.g.  make deb DEB_VERSION=0.1.0).
DEB_VERSION ?= $(shell git describe --tags --always 2>/dev/null | \
                sed 's/^v//; s/-\([0-9]*\)-g[0-9a-f]*/+\1/' | \
                grep -E '^[0-9]' || echo "0.0~git.$(shell date +%Y%m%d).$(shell git rev-parse --short HEAD 2>/dev/null)")
DEB_ARCH    ?= $(shell dpkg --print-architecture)

deb: build-dansal build-dansal_web build-dansal_admin build-dansal_webmin build-dansal_doc
	@set -e; \
	DEB_DIR=$$(mktemp -d /tmp/dansal-deb-XXXXXX); \
	trap 'rm -rf $$DEB_DIR' EXIT; \
	\
	install -d -m 755 $$DEB_DIR/DEBIAN; \
	install -d -m 755 $$DEB_DIR/usr/bin; \
	install -d -m 755 $$DEB_DIR/usr/lib/dansal; \
	install -d -m 755 $$DEB_DIR/usr/share/dansal/wiki; \
	install -d -m 755 $$DEB_DIR/$(SYSTEMDDIR); \
	install -d -m 755 $$DEB_DIR/etc/dansal; \
	install -d -m 755 $$DEB_DIR/etc/fail2ban/filter.d; \
	install -d -m 755 $$DEB_DIR/etc/fail2ban/jail.d; \
	\
	sed 's/VERSION_PLACEHOLDER/$(DEB_VERSION)/; s/amd64/$(DEB_ARCH)/' \
	    packaging/control > $$DEB_DIR/DEBIAN/control; \
	cp  packaging/conffiles                              $$DEB_DIR/DEBIAN/conffiles; \
	install -m 755 packaging/preinst                     $$DEB_DIR/DEBIAN/preinst; \
	install -m 755 packaging/postinst                    $$DEB_DIR/DEBIAN/postinst; \
	install -m 755 packaging/prerm                       $$DEB_DIR/DEBIAN/prerm; \
	install -m 755 packaging/postrm                      $$DEB_DIR/DEBIAN/postrm; \
	install -m 755 packaging/dansal_preflight            $$DEB_DIR/usr/lib/dansal/dansal_preflight; \
	install -m 755 dansal                                $$DEB_DIR/usr/bin/dansal; \
	install -m 755 dansal_web                            $$DEB_DIR/usr/bin/dansal-web; \
	install -m 755 dansal_admin                          $$DEB_DIR/usr/bin/dansal_admin; \
	install -m 755 dansal_webmin                         $$DEB_DIR/usr/bin/dansal-webmin; \
	install -m 755 dansal_doc                            $$DEB_DIR/usr/bin/dansal-doc; \
	install -m 644 wiki/*.md                             $$DEB_DIR/usr/share/dansal/wiki/; \
	cp -r wiki/images                                    $$DEB_DIR/usr/share/dansal/wiki/; \
	install -m 644 deploy/systemd/dansal.service                $$DEB_DIR/$(SYSTEMDDIR)/dansal.service; \
	install -m 644 deploy/systemd/dansal-web.service            $$DEB_DIR/$(SYSTEMDDIR)/dansal-web.service; \
	install -m 644 deploy/systemd/dansal-webmin.service         $$DEB_DIR/$(SYSTEMDDIR)/dansal-webmin.service; \
	install -m 644 deploy/systemd/dansal-doc.service            $$DEB_DIR/$(SYSTEMDDIR)/dansal-doc.service; \
	install -m 644 packaging/config.yaml                 $$DEB_DIR/etc/dansal/config.yaml; \
	install -m 644 packaging/web.yaml                    $$DEB_DIR/etc/dansal/web.yaml; \
	install -m 644 packaging/webmin.yaml                 $$DEB_DIR/etc/dansal/webmin.yaml; \
	install -m 644 packaging/doc.yaml                    $$DEB_DIR/etc/dansal/doc.yaml; \
	install -m 644 deploy/fail2ban/filter.d/dansal.conf  $$DEB_DIR/etc/fail2ban/filter.d/dansal.conf; \
	install -m 644 deploy/fail2ban/jail.d/dansal.conf    $$DEB_DIR/etc/fail2ban/jail.d/dansal.conf; \
	\
	dpkg-deb --build --root-owner-group $$DEB_DIR \
	    dansal_$(DEB_VERSION)_$(DEB_ARCH).deb; \
	echo "Built dansal_$(DEB_VERSION)_$(DEB_ARCH).deb"

# Deploy nginx configuration for a specific instance.
# Usage: sudo make deploy-nginx INSTANCE=prod
.ONESHELL:
deploy-nginx:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-nginx requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make deploy-nginx INSTANCE=prod)
endif
	set -e
	WEB_CONF=$(SYSCONFDIR)/$(INSTANCE)/web.yaml
	API_CONF=$(SYSCONFDIR)/$(INSTANCE)/config.yaml
	[ -f "$$WEB_CONF" ] || { echo "Error: $$WEB_CONF not found — run setup-instance first"; exit 1; }
	[ -f "$$API_CONF" ] || { echo "Error: $$API_CONF not found — run setup-instance first"; exit 1; }
	DOMAIN=$$(grep -E '^domain:' "$$WEB_CONF" | sed -E 's/domain:[[:space:]]*"?([^"[:space:]]+)"?.*/\1/')
	[ -z "$$DOMAIN" ] && { echo "Error: domain not set in $$WEB_CONF"; exit 1; }
	echo "$$DOMAIN" | grep -q '\.' || { echo "Error: domain '$$DOMAIN' looks invalid"; exit 1; }
	API_PORT=$$(grep -E '^  port:' "$$API_CONF" | head -1 | sed 's/.*:[[:space:]]*//')
	API_PORT=$${API_PORT:-8000}
	WEB_PORT=$$(grep -E '^listen:' "$$WEB_CONF" | sed -E 's/.*:([0-9]+).*/\1/')
	WEB_PORT=$${WEB_PORT:-8080}
	echo "Deploying nginx for instance '$(INSTANCE)': $$DOMAIN (api=$$API_PORT web=$$WEB_PORT)"
	install -d -m 755 /etc/nginx/conf.d
	rm -f /etc/nginx/conf.d/dansal.conf
	# Shared log_format definitions, installed once (idempotent copy) ahead of
	# any dansal-<instance>.conf that references them by name -- see #1117.
	install -m 644 deploy/nginx/dansal-log-formats.conf /etc/nginx/conf.d/00-dansal-log-formats.conf
	sed \
	    -e "s/events\.example\.com/$$DOMAIN/g" \
	    -e "s/127\.0\.0\.1:8000/127.0.0.1:$$API_PORT/g" \
	    -e "s/127\.0\.0\.1:8080/127.0.0.1:$$WEB_PORT/g" \
	    -e "s/\bdansal_api\b/dansal_api_$(INSTANCE)/g" \
	    -e "s/\bdansal_web\b/dansal_web_$(INSTANCE)/g" \
	    -e "s/zone=api_limit/zone=api_limit_$(INSTANCE)/g" \
	    -e "s/zone=auth_limit/zone=auth_limit_$(INSTANCE)/g" \
	    -e "s/zone=tiles_limit/zone=tiles_limit_$(INSTANCE)/g" \
	    -e "s/zone=conn_limit/zone=conn_limit_$(INSTANCE)/g" \
	    -e "s/limit_conn conn_limit/limit_conn conn_limit_$(INSTANCE)/g" \
	    -e "s/zone=bot_slow/zone=bot_slow_$(INSTANCE)/g" \
	    -e "s/zone=bot_verified/zone=bot_verified_$(INSTANCE)/g" \
	    deploy/nginx/dansal.conf > /etc/nginx/conf.d/dansal-$(INSTANCE).conf
	nginx -t || { rm -f /etc/nginx/conf.d/dansal-$(INSTANCE).conf; exit 1; }; systemctl reload nginx
	echo "Deployed /etc/nginx/conf.d/dansal-$(INSTANCE).conf"
	grep -qE '^\s*server_tokens\s+off\s*;' /etc/nginx/nginx.conf 2>/dev/null || \
	    echo "Warning: 'server_tokens off;' not found in /etc/nginx/nginx.conf — add it to the http{} block to hide the nginx version"

# Deploy nginx configuration for dansal-webmin for a specific instance.
# Usage: sudo make deploy-nginx-webmin INSTANCE=prod
.ONESHELL:
deploy-nginx-webmin:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-nginx-webmin requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make deploy-nginx-webmin INSTANCE=prod)
endif
	set -e
	WEBMIN_CONF=$(SYSCONFDIR)/$(INSTANCE)/webmin.yaml
	[ -f "$$WEBMIN_CONF" ] || { echo "Error: $$WEBMIN_CONF not found — run setup-instance first"; exit 1; }
	WEBMIN_DOMAIN=$$(grep -E '^webmin_domain:' "$$WEBMIN_CONF" | sed -E 's/webmin_domain:[[:space:]]*"?([^"[:space:]]+)"?.*/\1/')
	[ -z "$$WEBMIN_DOMAIN" ] && { echo "Error: webmin_domain not set in $$WEBMIN_CONF"; exit 1; }
	WEBMIN_PORT=$$(grep -E '^listen:' "$$WEBMIN_CONF" | sed -E 's/.*:([0-9]+).*/\1/')
	WEBMIN_PORT=$${WEBMIN_PORT:-8090}
	echo "Deploying nginx-webmin for instance '$(INSTANCE)': $$WEBMIN_DOMAIN (port=$$WEBMIN_PORT)"
	install -d -m 755 /etc/nginx/conf.d
	rm -f /etc/nginx/conf.d/dansal-webmin.conf
	API_CONF=$(SYSCONFDIR)/$(INSTANCE)/config.yaml
	PKI_DIR=$$(grep -E '^\s+pki_dir:' "$$API_CONF" 2>/dev/null | sed -E 's/.*:[[:space:]]*//' | tr -d '"')
	if [ -z "$$PKI_DIR" ]; then \
	    DB_PATH=$$(grep -E '^\s+db_path:' "$$API_CONF" 2>/dev/null | sed -E 's/.*:[[:space:]]*//' | tr -d '"'); \
	    if [ -n "$$DB_PATH" ]; then \
	        PKI_DIR=$$(dirname "$$DB_PATH")/pki; \
	    else \
	        PKI_DIR=$(STATEDIR)/pki; \
	    fi; \
	fi
	CA_CERT=$$PKI_DIR/ca.crt
	CRL=$$PKI_DIR/crl.pem
	sed \
	    -e "s/webmin\.example\.com/$$WEBMIN_DOMAIN/g" \
	    -e "s/127\.0\.0\.1:8090/127.0.0.1:$$WEBMIN_PORT/g" \
	    -e "s/\bdansal_webmin\b/dansal_webmin_$(INSTANCE)/g" \
	    -e "s/zone=conn_limit/zone=conn_limit_$(INSTANCE)/g" \
	    -e "s|/etc/dansal/mtls/ca\.crt|$$CA_CERT|g" \
	    -e "s|/etc/dansal/mtls/crl\.pem|$$CRL|g" \
	    deploy/nginx/dansal-webmin.conf > /etc/nginx/conf.d/dansal-webmin-$(INSTANCE).conf
	if [ ! -f "$$CA_CERT" ]; then \
	    sed -i \
	        -e '/ssl_verify_client/s/.*/    ssl_verify_client off;/' \
	        -e '/ssl_client_certificate/d' \
	        -e '/ssl_verify_depth/d' \
	        -e '/ssl_crl/d' \
	        /etc/nginx/conf.d/dansal-webmin-$(INSTANCE).conf; \
	    echo "  Note: mTLS disabled (no CA cert for this instance)"; \
	elif [ ! -f "$$CRL" ]; then \
	    sed -i -e '/ssl_crl/d' /etc/nginx/conf.d/dansal-webmin-$(INSTANCE).conf; \
	    echo "  Note: certificate revocation NOT enforced — no $$CRL."; \
	    echo "        Create it: sudo -u dansal /usr/lib/dansal/$(INSTANCE)/dansal_admin --config $$API_CONF mtls-crl-renew"; \
	    echo "        then re-run: sudo make deploy-nginx-webmin INSTANCE=$(INSTANCE)"; \
	else \
	    systemctl enable --now dansal-crl@$(INSTANCE).timer dansal-crl-reload@$(INSTANCE).path; \
	    echo "  Certificate revocation enforced ($$CRL); renewal timer and nginx reload on change enabled."; \
	fi
	nginx -t || { rm -f /etc/nginx/conf.d/dansal-webmin-$(INSTANCE).conf; exit 1; }
	systemctl reload nginx
	echo "Deployed /etc/nginx/conf.d/dansal-webmin-$(INSTANCE).conf"

# Deploy nginx configuration for dansal-doc for a specific instance.
# Usage: sudo make deploy-nginx-doc INSTANCE=prod
.ONESHELL:
deploy-nginx-doc:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-nginx-doc requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make deploy-nginx-doc INSTANCE=prod)
endif
	set -e
	DOC_CONF=$(SYSCONFDIR)/$(INSTANCE)/doc.yaml
	[ -f "$$DOC_CONF" ] || { echo "Error: $$DOC_CONF not found — run setup-instance first"; exit 1; }
	DOC_DOMAIN=$$(grep -E '^domain:' "$$DOC_CONF" | sed -E 's/domain:[[:space:]]*"?([^"[:space:]]+)"?.*/\1/')
	[ -z "$$DOC_DOMAIN" ] && { echo "Error: domain not set in $$DOC_CONF"; exit 1; }
	echo "$$DOC_DOMAIN" | grep -q '\.' || { echo "Error: domain '$$DOC_DOMAIN' looks invalid"; exit 1; }
	DOC_PORT=$$(grep -E '^listen:' "$$DOC_CONF" | sed -E 's/.*:([0-9]+).*/\1/')
	DOC_PORT=$${DOC_PORT:-8070}
	echo "Deploying nginx-doc for instance '$(INSTANCE)': $$DOC_DOMAIN (port=$$DOC_PORT)"
	install -d -m 755 /etc/nginx/conf.d
	rm -f /etc/nginx/conf.d/dansal-doc.conf
	sed \
	    -e "s/doc\.example\.com/$$DOC_DOMAIN/g" \
	    -e "s/127\.0\.0\.1:8070/127.0.0.1:$$DOC_PORT/g" \
	    -e "s/\bdansal_doc\b/dansal_doc_$(INSTANCE)/g" \
	    -e "s/zone=doc_conn_limit/zone=doc_conn_limit_$(INSTANCE)/g" \
	    -e "s/limit_conn doc_conn_limit/limit_conn doc_conn_limit_$(INSTANCE)/g" \
	    deploy/nginx/dansal-doc.conf > /etc/nginx/conf.d/dansal-doc-$(INSTANCE).conf
	nginx -t || { rm -f /etc/nginx/conf.d/dansal-doc-$(INSTANCE).conf; exit 1; }
	systemctl reload nginx
	echo "Deployed /etc/nginx/conf.d/dansal-doc-$(INSTANCE).conf"

# Install the global catch-all server block that rejects requests with an
# unrecognized Host header. One-time, independent of INSTANCE.
# Install brotli for nginx.org's nginx + auto-rebuild on nginx upgrades (#1342).
# Usage: sudo make install-nginx-brotli
install-nginx-brotli:
	@[ "$(shell id -u)" = "0" ] || { echo "install-nginx-brotli requires root"; exit 1; }
	scripts/install-nginx-brotli

# Usage: sudo make deploy-nginx-default
.ONESHELL:
deploy-nginx-default:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-nginx-default requires root"; exit 1; }
	set -e
	install -d -m 755 /etc/nginx/conf.d
	install -m 644 deploy/nginx/00-default-catchall.conf /etc/nginx/conf.d/00-default-catchall.conf
	nginx -t || { rm -f /etc/nginx/conf.d/00-default-catchall.conf; exit 1; }
	systemctl reload nginx
	echo "Deployed /etc/nginx/conf.d/00-default-catchall.conf"

# Host-wide HTTP/3 settings (#2444): the one `listen 443 quic reuseport
# default_server` and quic_host_key. Once per host. Creates the key if
# missing, checks with nginx -t, does NOT restart: reuseport only takes
# effect after `systemctl restart nginx`, which briefly interrupts every site.
# An installed catch-all whose QUIC block was uncommented would be a second
# QUIC default_server, so it is replaced by the current one (no QUIC block).
# Usage: sudo make deploy-nginx-quic
.ONESHELL:
deploy-nginx-quic:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-nginx-quic requires root"; exit 1; }
	set -e
	install -d -m 755 /etc/nginx/conf.d
	if [ ! -s /etc/nginx/quic_host.key ]; then
		( umask 077; openssl rand -out /etc/nginx/quic_host.key 80 )
		echo "Created /etc/nginx/quic_host.key"
	fi
	catchall=/etc/nginx/conf.d/00-default-catchall.conf
	if [ -f $$catchall ] && grep -Eq '^[[:space:]]*listen[^#]*quic[^#]*default_server' $$catchall; then
		cp -p $$catchall $$catchall.bak-quic
		install -m 644 deploy/nginx/00-default-catchall.conf $$catchall
		echo "Replaced $$catchall (its QUIC block moves to 00-quic.conf); old copy: $$catchall.bak-quic"
	fi
	install -m 644 deploy/nginx/00-quic.conf /etc/nginx/conf.d/00-quic.conf
	if ! nginx -t; then
		rm -f /etc/nginx/conf.d/00-quic.conf
		[ ! -f $$catchall.bak-quic ] || mv $$catchall.bak-quic $$catchall
		echo "nginx -t failed, 00-quic.conf taken out again. A site with its own 'reuseport' or 'quic default_server' on 443 must drop it first."
		exit 1
	fi
	echo "Deployed /etc/nginx/conf.d/00-quic.conf. nginx NOT restarted."
	echo "Activate: sudo systemctl restart nginx  (short interruption of all sites)"
	echo "Check: 20x curl --http3-only https://<domain>/  -> all 200; plus http3check.net"

# Deploy fail2ban filter + jail for a specific instance (#1482): every
# dansal/dansal-web unit is a systemd template (dansal@<instance>.service),
# but deploy/fail2ban/jail.d/*.conf ships hardcoded for the bare
# dansal.service/dansal-web.service names the legacy non-instanced `make
# install` target uses — journalmatch never matches an instanced unit, so
# the jail silently bans nothing. Template it the same way deploy-nginx
# templates events.example.com -> $DOMAIN: substitute the unit name and
# give the jail section its own name per instance (jail.d/*.conf sections
# are merged across files, so two instances both named [dansal] would
# collide and the second file read would silently win).
# Usage: sudo make deploy-fail2ban INSTANCE=prod
.ONESHELL:
deploy-fail2ban:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-fail2ban requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make deploy-fail2ban INSTANCE=prod)
endif
	set -e
	if [ ! -d /etc/fail2ban ]; then \
	    echo "fail2ban not found — skipping (templates in deploy/fail2ban/)"; \
	    exit 0; \
	fi
	install -d -m 755 /etc/fail2ban/filter.d /etc/fail2ban/jail.d
	# Filters have no instance-specific content (same regex for every
	# instance), installed once (idempotent copy), same convention as
	# deploy-nginx's shared log_format file.
	install -m 644 deploy/fail2ban/filter.d/dansal.conf     /etc/fail2ban/filter.d/dansal.conf
	install -m 644 deploy/fail2ban/filter.d/dansal-web.conf /etc/fail2ban/filter.d/dansal-web.conf
	install -m 644 deploy/fail2ban/filter.d/dansal-scanner.conf /etc/fail2ban/filter.d/dansal-scanner.conf
	sed \
	    -e "s/\[dansal\]/[dansal-$(INSTANCE)]/" \
	    -e "s/_SYSTEMD_UNIT=dansal\.service/_SYSTEMD_UNIT=dansal@$(INSTANCE).service/" \
	    deploy/fail2ban/jail.d/dansal.conf > /etc/fail2ban/jail.d/dansal-$(INSTANCE).conf
	sed \
	    -e "s/\[dansal-web\]/[dansal-web-$(INSTANCE)]/" \
	    -e "s/_SYSTEMD_UNIT=dansal-web\.service/_SYSTEMD_UNIT=dansal-web@$(INSTANCE).service/" \
	    deploy/fail2ban/jail.d/dansal-web.conf > /etc/fail2ban/jail.d/dansal-web-$(INSTANCE).conf
	# Scanner jail (#1878): the instance's access log, named after its domain.
	WEB_CONF=$(SYSCONFDIR)/$(INSTANCE)/web.yaml
	[ -f "$$WEB_CONF" ] || { echo "Error: $$WEB_CONF not found — run setup-instance first"; exit 1; }
	SCANNER_DOMAIN=$$(grep -E '^domain:' "$$WEB_CONF" | sed -E 's/domain:[[:space:]]*"?([^"[:space:]]+)"?.*/\1/')
	[ -z "$$SCANNER_DOMAIN" ] && { echo "Error: domain not set in $$WEB_CONF"; exit 1; }
	sed \
	    -e "s/events\.example\.com/$$SCANNER_DOMAIN/g" \
	    -e "s/\[dansal-scanner\]/[dansal-scanner-$(INSTANCE)]/" \
	    -e "s|__SERVER_IPS__|$$(hostname -I 2>/dev/null | xargs)|" \
	    deploy/fail2ban/jail.d/dansal-scanner.conf > /etc/fail2ban/jail.d/dansal-scanner-$(INSTANCE).conf
	# A broken jail would make the reload below fail silently: test the
	# config first and drop the scanner jail again if it doesn't parse.
	if command -v fail2ban-client >/dev/null && ! fail2ban-client -t >/dev/null 2>&1; then \
	    rm -f /etc/fail2ban/jail.d/dansal-scanner-$(INSTANCE).conf; \
	    echo "Error: fail2ban config test failed, dansal-scanner-$(INSTANCE).conf removed"; exit 1; \
	fi
	systemctl reload fail2ban 2>/dev/null || true
	echo "Deployed /etc/fail2ban/jail.d/dansal-$(INSTANCE).conf, dansal-web-$(INSTANCE).conf and dansal-scanner-$(INSTANCE).conf"

# Deploy logrotate config for one instance's nginx logs (#1481, compliance
# G7): the per-domain access/error/feed log files deploy-nginx creates
# aren't guaranteed to be covered by the distro's own /etc/logrotate.d/nginx
# glob (see deploy/nginx/README.md) -- ship an explicit, instance-scoped
# stanza so retention doesn't depend on that. Templated the same way
# deploy-nginx templates events.example.com -> $DOMAIN.
# Usage: sudo make deploy-logrotate INSTANCE=prod
.ONESHELL:
deploy-logrotate:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-logrotate requires root"; exit 1; }
ifndef INSTANCE
	$(error INSTANCE is required: sudo make deploy-logrotate INSTANCE=prod)
endif
	set -e
	WEB_CONF=$(SYSCONFDIR)/$(INSTANCE)/web.yaml
	[ -f "$$WEB_CONF" ] || { echo "Error: $$WEB_CONF not found — run setup-instance first"; exit 1; }
	DOMAIN=$$(grep -E '^domain:' "$$WEB_CONF" | sed -E 's/domain:[[:space:]]*"?([^"[:space:]]+)"?.*/\1/')
	[ -z "$$DOMAIN" ] && { echo "Error: domain not set in $$WEB_CONF"; exit 1; }
	echo "$$DOMAIN" | grep -q '\.' || { echo "Error: domain '$$DOMAIN' looks invalid"; exit 1; }
	install -d -m 755 /etc/logrotate.d
	sed -e "s/events\.example\.com/$$DOMAIN/g" deploy/logrotate/dansal.conf > /etc/logrotate.d/dansal-$(INSTANCE)
	# logrotate -d exits 0 even on a malformed stanza (unknown directives
	# just get a warning and are skipped), so check its own "Handling N
	# logs" summary rather than the exit code.
	logrotate -d /etc/logrotate.d/dansal-$(INSTANCE) 2>&1 | grep -q "Handling 1 logs" || \
	    { echo "Error: logrotate did not recognise the generated stanza"; rm -f /etc/logrotate.d/dansal-$(INSTANCE); exit 1; }
	echo "Deployed /etc/logrotate.d/dansal-$(INSTANCE)"

# Deploy both web application and nginx configuration for an instance.
# Usage: sudo make deploy-full INSTANCE=prod
deploy-full: deploy deploy-nginx deploy-fail2ban deploy-logrotate

# WordPress plugin — zip and deploy targets.
WP_PLUGIN_DIR ?= /srv/wordpress/balfolk.social/wp-content/plugins
WP_PLUGIN_SRC := wp-dansal/dansal-events-embed

# Build a standard WordPress plugin zip (upload via WP admin > Plugins > Add New).
# Output: dansal-events-embed.zip
wp-zip:
	rm -f dansal-events-embed.zip
	cd wp-dansal && zip -r ../dansal-events-embed.zip dansal-events-embed/
	@echo "Built dansal-events-embed.zip"

# Copy plugin files directly into a WordPress installation.
# Usage: sudo make deploy-wp
#        sudo make deploy-wp WP_PLUGIN_DIR=/path/to/wp-content/plugins
deploy-wp:
	@[ "$(shell id -u)" = "0" ] || { echo "deploy-wp requires root"; exit 1; }
	install -d -m 755 $(WP_PLUGIN_DIR)/dansal-events-embed
	install -m 644 $(WP_PLUGIN_SRC)/dansal-events-embed.php \
	    $(WP_PLUGIN_DIR)/dansal-events-embed/dansal-events-embed.php
	@echo "Deployed to $(WP_PLUGIN_DIR)/dansal-events-embed"
