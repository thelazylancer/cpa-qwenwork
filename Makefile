PLUGIN_ID := cpa-qwenwork-intl
VERSION ?= 0.3.7
GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)
PLUGIN_EXT := $(if $(filter darwin,$(GOOS)),dylib,$(if $(filter windows,$(GOOS)),dll,so))

.PHONY: test vet build clean

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

build:
	mkdir -p build
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -buildvcs=false -trimpath -buildmode=c-shared \
		-ldflags "-s -w -X main.version=$(VERSION)" \
		-o build/$(PLUGIN_ID).$(PLUGIN_EXT) .
	rm -f build/$(PLUGIN_ID).h

clean:
	rm -rf build dist
