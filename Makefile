IMAGE ?= monobank-firefly-sync:test

.PHONY: build test fmt vet docker run

build:
	CGO_ENABLED=0 go build -trimpath -o app .

test:
	go test -count=1 ./...

fmt:
	gofmt -w .

vet:
	go vet ./...

docker:
	docker build -t $(IMAGE) .

run: build
	./scripts/startup.sh
