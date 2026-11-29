# bunshin. The engine and the guest agent build with gcc alone; the command line tool
# builds with Go and nothing but its standard library.
CC      ?= gcc
CFLAGS  ?= -O2 -g -Wall -Wextra -Wno-unused-parameter
GO      ?= go
B       := build
# Guest kernel. On WSL2 the kernel that ships with WSL has everything built in.
KERNEL  ?= /mnt/c/Program Files/WSL/tools/kernel

VMM_SRC := vmm/main.c vmm/kvm.c vmm/boot.c vmm/devices.c vmm/util.c vmm/sandbox.c
AGENT_SRC := guest/agent.c guest/x11.c

all: $(B)/bunshin-vmm $(B)/bunshin

$(B)/bunshin: $(shell find cmd internal skills -type f) go.mod | $(B)
	$(GO) build -trimpath -buildvcs=false -o $@ ./cmd/bunshin

$(B)/bunshin-agent: $(AGENT_SRC) guest/agent.h | $(B)
	$(CC) $(CFLAGS) -static -o $@ $(AGENT_SRC)
	strip $@

$(B)/bunshin-vmm: $(VMM_SRC) vmm/vmm.h vmm/agent_blob.S $(B)/bunshin-agent
	$(CC) $(CFLAGS) -pthread -DAGENT_PATH='"$(B)/bunshin-agent"' -o $@ $(VMM_SRC) vmm/agent_blob.S

$(B):
	mkdir -p $(B)

test:
	$(GO) vet ./...
	$(GO) test -buildvcs=false ./...

# Boots real machines: needs KVM, a guest kernel and Xvfb. Downloads nothing.
test-integration: all
	sh tests/integration.sh $(B)

# Rebuilds the logo, the site and the console page from web/.
pages:
	python3 web/build.py

# Hostile input against the device code, under the sanitizers. No KVM needed.
fuzz: | $(B)
	$(CC) -g -O1 -fsanitize=address,undefined -fno-sanitize-recover=all -Wno-unused-parameter -pthread \
		-o $(B)/fuzz_devices tests/fuzz_devices.c vmm/devices.c vmm/util.c
	$(B)/fuzz_devices 3000000 1
	$(B)/fuzz_devices 3000000 0x9e3779b97f4a7c15
	$(GO) test -buildvcs=false -run '^$$' -fuzz FuzzAgentStream -fuzztime 20s ./internal/agent

PREFIX ?= $(HOME)/.local
install: all
	install -d $(PREFIX)/bin
	install -m 755 $(B)/bunshin-vmm $(B)/bunshin $(PREFIX)/bin/

# The archive attached to a release: both programs, linked statically so they run on any
# x86-64 Linux whatever its C library, plus the licence files and a checksum.
VERSION := $(shell sed -n 's/^const version = "\(.*\)"/\1/p' cmd/bunshin/main.go)
R       := bunshin-$(VERSION)-linux-amd64
release: $(B)/bunshin-agent
	rm -rf $(B)/$(R) && mkdir -p $(B)/$(R)
	$(CC) $(CFLAGS) -static -pthread -DAGENT_PATH='"$(B)/bunshin-agent"' -o $(B)/$(R)/bunshin-vmm $(VMM_SRC) vmm/agent_blob.S
	strip $(B)/$(R)/bunshin-vmm
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -buildvcs=false -ldflags='-s -w' -o $(B)/$(R)/bunshin ./cmd/bunshin
	cp LICENSE NOTICE THIRD_PARTY_NOTICES.md README.md CHANGELOG.md $(B)/$(R)/
	tar -C $(B) --sort=name --owner=0 --group=0 --numeric-owner -czf $(B)/$(R).tar.gz $(R)
	cd $(B) && sha256sum $(R).tar.gz > $(R).tar.gz.sha256

clean:
	rm -rf $(B)

.PHONY: all test test-integration fuzz pages install release clean
