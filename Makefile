.PHONY: test build plugins

test:
	go test ./...

build:
	go build ./...

plugins:
	go build -o bin/metricplugin ./cmd/metricplugin
	go build -o bin/logplugin ./cmd/logplugin
