PREFIX ?= /usr/local
LIBSIGNAL_VER ?= v0.106.1
LIBSIGNAL_DIR ?= $(shell if [ -f "$(CURDIR)/.build/lib/libsignal_ffi.a" ]; then echo "$(CURDIR)/.build/lib"; elif [ -f "$(CURDIR)/../Signum/.build/lib/libsignal_ffi.a" ]; then echo "$(CURDIR)/../Signum/.build/lib"; else echo "$(CURDIR)/.build/lib"; fi)
LIBSIGNAL_A := $(LIBSIGNAL_DIR)/libsignal_ffi.a

chorus: *.go go.mod go.sum qml/main.qml emoji/emoji.tsv assets/chorus.svg $(LIBSIGNAL_A)
	CGO_ENABLED=1 LIBRARY_PATH="$(LIBSIGNAL_DIR)$${LIBRARY_PATH:+:$$LIBRARY_PATH}" \
		go build -trimpath -ldflags="-s -w" -o chorus .

$(LIBSIGNAL_A):
	mkdir -p "$(LIBSIGNAL_DIR)"
	if [ ! -d .build/libsignal ]; then \
		git clone --depth 1 --branch "$(LIBSIGNAL_VER)" https://github.com/signalapp/libsignal.git .build/libsignal; \
	fi
	cd .build/libsignal && RUSTFLAGS="-Ctarget-feature=-crt-static" RUSTC_WRAPPER="" \
		cargo build -p libsignal-ffi --profile=release
	cp .build/libsignal/target/release/libsignal_ffi.a "$(LIBSIGNAL_A)"

test: $(LIBSIGNAL_A)
	CGO_ENABLED=1 LIBRARY_PATH="$(LIBSIGNAL_DIR)$${LIBRARY_PATH:+:$$LIBRARY_PATH}" \
		go test ./...

install: chorus
	install -Dm755 chorus $(DESTDIR)$(PREFIX)/bin/chorus
	install -Dm644 chorus.desktop $(DESTDIR)$(PREFIX)/share/applications/chorus.desktop
	install -Dm644 assets/chorus.svg $(DESTDIR)$(PREFIX)/share/icons/hicolor/scalable/apps/chorus.svg

clean:
	rm -f chorus

.PHONY: test install clean
