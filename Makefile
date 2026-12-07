# SPDX-License-Identifier: MIT
# geforce-sriov 0.6.3 top-level build (static Go CLI + minimal C hook/livepatch).

VERSION := 0.6.3

GO      ?= go
GOOS    ?= linux
GOARCH  ?= amd64
PREFIX  ?= /usr/local
DESTDIR ?=
BINDIR  := $(PREFIX)/bin
LIBDIR  := $(PREFIX)/lib/geforce-sriov
DATADIR := $(PREFIX)/share/geforce-sriov
KDIR    ?= /lib/modules/$(shell uname -r)/build
REPORT  ?= check-report.txt

BIN     := build/geforce-sriov
HOOK    := hook/libgeforce_sriov.so
LDFLAGS := -s -w -X main.version=$(VERSION)

GUEST_TOOLS_PIN := guest-tools/iso.sha256
GUEST_TOOLS_SRC := $(shell find guest-tools -type f ! -name '.*')
GT_ISO          := geforce-sriov-guest-tools-$(VERSION).iso
DIST_NAME       := geforce-sriov-$(VERSION)

GUEST_TESTS := $(filter-out tests/guest-tools/test-linux-real-libraries.sh,$(wildcard tests/guest-tools/test-*.sh))
DOC_TESTS   := $(wildcard tests/docs/test-*.sh)

.PHONY: all hook module module-plm test check check-report iso install uninstall dist clean

all: $(BIN) $(HOOK)

$(BIN): $(shell find cmd internal -type f -name '*.go') assets.go go.mod
	@mkdir -p $(dir $@)
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -trimpath -buildvcs=false -ldflags "$(LDFLAGS)" -o $@ ./cmd/geforce-sriov

hook: $(HOOK)

$(HOOK):
	$(MAKE) -C hook all

module:
	$(MAKE) -C kernel KDIR="$(KDIR)"
	$(MAKE) -C kernel-plm KDIR="$(KDIR)"

module-plm:
	$(MAKE) -C kernel-plm KDIR="$(KDIR)"

test check: all
	$(GO) test -race -count=1 ./...
	$(MAKE) --no-print-directory -C hook check
	@for t in $(GUEST_TESTS) $(DOC_TESTS); do \
		echo "=== $$t ==="; \
		sh "$$t" || exit $$?; \
	done

check-report:
	@start=$$(date +%s); \
	commit=$$(git rev-parse --short HEAD 2>/dev/null || echo unknown); \
	dirty=$$(git status --porcelain 2>/dev/null | wc -l); \
	{ \
		echo "commit=$$commit dirty=$$dirty version=$(VERSION)"; \
		$(MAKE) --no-print-directory check; \
	} >"$(REPORT)" 2>&1; rc=$$?; \
	elapsed=$$(( $$(date +%s) - start )); \
	echo "exit_code=$$rc elapsed_s=$$elapsed" >>"$(REPORT)"; \
	echo "check-report: $(REPORT) (exit $$rc, $${elapsed}s)"; \
	exit $$rc

iso: $(GT_ISO)

$(GT_ISO): scripts/build-guest-tools-iso.sh $(GUEST_TOOLS_PIN) $(GUEST_TOOLS_SRC)
	sh scripts/build-guest-tools-iso.sh $@.tmp
	@got=$$(sha256sum $@.tmp | cut -d' ' -f1); \
	want=$$(tr -d ' \n' < $(GUEST_TOOLS_PIN)); \
	if [ "$$got" != "$$want" ]; then \
		rm -f $@.tmp; \
		echo "$(GT_ISO) SHA-256 mismatch (got $$got, want $$want)" >&2; \
		exit 1; \
	fi
	mv $@.tmp $@

install: $(HOOK)
	@if [ ! -x "$(BIN)" ]; then $(MAKE) $(BIN); fi
	install -d "$(DESTDIR)$(BINDIR)" "$(DESTDIR)$(LIBDIR)" \
		"$(DESTDIR)$(DATADIR)/kernel" "$(DESTDIR)$(DATADIR)/kernel-plm" \
		"$(DESTDIR)$(DATADIR)/include" "$(DESTDIR)$(DATADIR)/guest-tools"
	install -m 0755 $(BIN) "$(DESTDIR)$(BINDIR)/geforce-sriov"
	sh scripts/install-cli-aliases.sh install "$(DESTDIR)" "$(BINDIR)"
	install -m 0755 $(HOOK) "$(DESTDIR)$(LIBDIR)/libgeforce_sriov.so"
	install -m 0644 kernel/geforce_sriov.c kernel/Kbuild kernel/Makefile kernel/dkms.conf \
		"$(DESTDIR)$(DATADIR)/kernel/"
	install -m 0644 kernel-plm/*.c kernel-plm/*.h kernel-plm/Kbuild kernel-plm/Makefile kernel-plm/dkms.conf \
		"$(DESTDIR)$(DATADIR)/kernel-plm/"
	install -m 0644 include/gs_devices.h "$(DESTDIR)$(DATADIR)/include/"
	cp -R guest-tools/. "$(DESTDIR)$(DATADIR)/guest-tools/"
	install -m 0644 config/config.example "$(DESTDIR)$(DATADIR)/config.example"

uninstall:
	@if [ -z "$(DESTDIR)" ]; then \
		if [ -x "$(BINDIR)/geforce-sriov" ]; then \
			"$(BINDIR)/geforce-sriov" uninstall; \
		elif [ -x "$(BIN)" ]; then \
			./$(BIN) uninstall; \
		fi; \
	fi
	sh scripts/install-cli-aliases.sh uninstall "$(DESTDIR)" "$(BINDIR)"
	rm -f "$(DESTDIR)$(BINDIR)/geforce-sriov"
	rm -rf "$(DESTDIR)$(LIBDIR)" "$(DESTDIR)$(DATADIR)"

dist: $(BIN) $(GT_ISO)
	rm -rf dist
	mkdir -p dist/$(DIST_NAME)/build
	git archive HEAD | tar -x -C dist/$(DIST_NAME)
	install -m 0755 $(BIN) dist/$(DIST_NAME)/build/geforce-sriov
	@if ldd dist/$(DIST_NAME)/build/geforce-sriov 2>&1 | grep -q '=>'; then \
		echo "ERROR: dist/$(DIST_NAME)/build/geforce-sriov is dynamically linked" >&2; \
		exit 1; \
	fi
	cp $(GT_ISO) dist/$(DIST_NAME)/
	tar -C dist --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner \
		--mode=u+rw,go=rX -cf - $(DIST_NAME) | gzip -n > dist/$(DIST_NAME).tar.gz
	@sha256sum dist/$(DIST_NAME).tar.gz
	sh tests/docs/test-no-nvidia-files.sh dist/$(DIST_NAME).tar.gz

clean:
	rm -rf build dist $(GT_ISO) $(GT_ISO).tmp $(REPORT)
	$(MAKE) -C hook clean
	@if [ -d "$(KDIR)" ]; then $(MAKE) -C kernel KDIR="$(KDIR)" clean; fi
	@if [ -d "$(KDIR)" ]; then $(MAKE) -C kernel-plm KDIR="$(KDIR)" clean; fi
