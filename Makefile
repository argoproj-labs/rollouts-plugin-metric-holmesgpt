PLUGIN_NAME    := holmesgpt-metric-plugin
IMAGE          ?= holmesgpt-argo-rollouts-metric-plugin
IMAGE_TAG      ?= latest
DIST           := dist

.PHONY: build
build:
	CGO_ENABLED=0 go build -o $(DIST)/$(PLUGIN_NAME) .

.PHONY: build-linux-amd64
build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o $(DIST)/$(PLUGIN_NAME)-linux-amd64 .

.PHONY: build-linux-arm64
build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o $(DIST)/$(PLUGIN_NAME)-linux-arm64 .

.PHONY: build-all
build-all: build-linux-amd64 build-linux-arm64

.PHONY: test
test:
	go test ./... -v

.PHONY: vet
vet:
	go vet ./...

.PHONY: image
image:
	docker build -t $(IMAGE):$(IMAGE_TAG) .

.PHONY: clean
clean:
	rm -rf $(DIST)
