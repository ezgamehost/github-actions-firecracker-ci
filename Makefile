GOLANGCI_LINT_VERSION := v2.16.0
GOLANGCI_LINT := bin/tools/$(GOLANGCI_LINT_VERSION)/golangci-lint
GOLANGCI_LINT_SOURCE := https://raw.githubusercontent.com/golangci/golangci-lint
INSTALLER_SHA256 := 1022ddb4d87ed252350ed03fc9677e250a4ae95cc6bcd4658c2a20a8a23d390f

.PHONY: check build coverage fmt hooks lint race test

check: lint build test

build:
	go build -o bin/ ./cmd/...

fmt: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) fmt ./...

hooks: $(GOLANGCI_LINT)
	git config --local core.hooksPath .githooks

lint: $(GOLANGCI_LINT)
	go mod tidy -diff
	$(GOLANGCI_LINT) run ./...

test:
	go test ./...

race:
	go test -race -shuffle=on ./...

coverage:
	go test -coverpkg=./... -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -n 1

$(GOLANGCI_LINT):
	mkdir -p $(@D)
	curl -fsSL $(GOLANGCI_LINT_SOURCE)/$(GOLANGCI_LINT_VERSION)/install.sh -o $(@D)/install.sh
	echo "$(INSTALLER_SHA256)  $(@D)/install.sh" | shasum -a 256 -c -
	sh $(@D)/install.sh -b $(@D) $(GOLANGCI_LINT_VERSION)
