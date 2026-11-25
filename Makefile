.PHONY: all test fmt fmt-check build run install demo-video site-video shared ctest rust cpp check clean stress stress-quick

GOCACHE := $(CURDIR)/.gocache
GO      ?= go
CC      ?= cc
BUILD   := $(CURDIR)/build
CFLAGS  ?= -O2 -Wall -Wextra

UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
SHARED_EXT := dylib
else
SHARED_EXT := so
endif
SHARED_LIB := $(BUILD)/libsoldierdb.$(SHARED_EXT)

ifeq ($(UNAME_S),Darwin)
# cgo leaves a bare install name on macOS, which rpath cannot resolve. Give the
# library an @rpath install name so clients can embed $(BUILD) as their rpath.
FIX_INSTALL_NAME := install_name_tool -id @rpath/libsoldierdb.dylib $(SHARED_LIB)
else
FIX_INSTALL_NAME := true
endif

export GOCACHE

all: build

test:
	$(GO) test ./...

fmt:
	gofmt -w ./cmd ./engine ./capi ./internal

fmt-check:
	@out="$$(gofmt -l ./cmd ./engine ./capi ./internal 2>/dev/null)"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

build:
	mkdir -p $(BUILD)
	$(GO) build -o $(BUILD)/soldierdb ./cmd/soldierdb

run:
	$(GO) run ./cmd/soldierdb -db soldierdb.db

# Installs the soldierdb shell into $(GOBIN) (or $(GOPATH)/bin) so it runs
# from any directory. Outside the repo it opens ~/.soldierdb/soldierdb.db
# unless -db or $$SOLDIERDB_DB says otherwise.
install:
	$(GO) install ./cmd/soldierdb
	@echo "installed: $$(command -v soldierdb || echo "$$($(GO) env GOPATH)/bin/soldierdb, add that folder to PATH")"

# Record the shell in a pty and render it to build/demo/soldierdb-terminal.mp4
# (needs python3 with Pillow, and ffmpeg).
demo-video:
	mkdir -p $(BUILD)/demo
	rm -f $(BUILD)/demo/demo.db
	$(GO) build -o $(BUILD)/demo/soldierdb ./cmd/soldierdb
	python3 scripts/demo/record.py $(BUILD)/demo/demo.json $(BUILD)/demo/demo.db $(BUILD)/demo/soldierdb
	python3 scripts/demo/render.py $(BUILD)/demo/demo.json $(BUILD)/demo/soldierdb-terminal.mp4

# Refresh the landing page's shell recording and its poster frame.
site-video: demo-video
	mkdir -p site/media
	python3 scripts/demo/render.py $(BUILD)/demo/demo.json $(BUILD)/demo/shell-bare.mp4 --bare
	ffmpeg -y -loglevel error -i $(BUILD)/demo/shell-bare.mp4 -c:v libx264 -preset slow -crf 24 \
		-pix_fmt yuv420p -movflags +faststart -an site/media/soldierdb-shell.mp4
	ffmpeg -y -loglevel error -sseof -0.1 -i $(BUILD)/demo/shell-bare.mp4 -frames:v 1 -q:v 3 site/media/soldierdb-shell.jpg

# Stress tests write results.json and report.html to $(BUILD)/stress. The
# binary is built first because crash-recovery starts copies of itself.
stress:
	mkdir -p $(BUILD)
	$(GO) build -o $(BUILD)/soldierdb-stress ./cmd/soldierdb-stress
	$(BUILD)/soldierdb-stress -profile standard -out $(BUILD)/stress

stress-quick:
	mkdir -p $(BUILD)
	$(GO) build -o $(BUILD)/soldierdb-stress ./cmd/soldierdb-stress
	$(BUILD)/soldierdb-stress -profile quick -out $(BUILD)/stress

shared:
	mkdir -p $(BUILD)
	$(GO) build -buildmode=c-shared -o $(SHARED_LIB) ./capi
	$(FIX_INSTALL_NAME)

ctest: shared
	$(CC) $(CFLAGS) -std=c11 -I$(BUILD) capi/test/smoke.c $(SHARED_LIB) \
		-Wl,-rpath,$(BUILD) -o $(BUILD)/capi_smoke
	rm -f $(BUILD)/capi_smoke.db
	$(BUILD)/capi_smoke $(BUILD)/capi_smoke.db

rust: shared
	cargo test --manifest-path clients/rust/Cargo.toml
	cargo build --manifest-path clients/rust/Cargo.toml --release

cpp: shared
	cmake -S clients/cpp -B $(BUILD)/cpp -DCMAKE_BUILD_TYPE=Release
	cmake --build $(BUILD)/cpp --parallel
	ctest --test-dir $(BUILD)/cpp --output-on-failure

check: fmt-check test ctest rust cpp
	@echo "ok"

clean:
	rm -rf $(BUILD) .gocache clients/rust/target
