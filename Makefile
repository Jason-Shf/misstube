.PHONY: build test vet run docker

build:
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=dev" -o misstube .

test:
	go test ./...

vet:
	go vet ./...

run: build
	MISSTUBE_DOWNLOAD_DIR=./downloads MISSTUBE_DATA_DIR=./data ./misstube

docker:
	docker build -t misstube:latest .
