GOFLAGS ?= -p=2
export GOFLAGS

.PHONY: build test vet docs validate-examples testacc

build:
	go build -o terraform-provider-aep .

test:
	go test ./...

vet:
	go vet ./...

# Regenerates docs/ from the schema, templates/ and examples/.
docs:
	go generate ./...

validate-examples:
	./scripts/validate-examples.sh

# Acceptance tests create objects: run them only against a test stand.
testacc:
	TF_ACC=1 go test -v -count=1 -timeout 150m -run '^TestAcc' ./internal/provider
