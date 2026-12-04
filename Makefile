.PHONY : docker-build docker-push docker-tag docker-pull release-noctool check_current_branch

PYTHON_DIRS			= src
COMPOSE_FILES		= docker-compose.yaml
CENTRAL_SKIP		= test test-coverage
PYTHON_TOOLS		= ruff bandit pip-audit
GOSEC_EXCLUDE_DIRS	= internal/gen

NAME 					:= eduseal
LDFLAGS                 := -ldflags "-w -s --extldflags '-static'"
VENV					:= .venv
PYTHON					:= $(VENV)/bin/python
PIPSYNC					:= $(VENV)/bin/pip-sync --index-url https://pypi.sunet.se/simple --python-executable $(PYTHON)

test: test-verifier go-test

test-verifier: $(VENV)
	$(info Testing verifier)
	PYTHONPATH=src $(VENV)/bin/pytest -v src

test-coverage: $(VENV)
	PYTHONPATH=src $(VENV)/bin/pytest --cov=src --cov-report=term-missing --cov-report=xml:coverage.xml src

sync_py_deps: $(VENV)
	$(PIPSYNC) requirements.txt

$(VENV):
	$(info Creating Python virtual environment in $(VENV))
	python3 -m venv $(VENV)
	$(VENV)/bin/pip install --upgrade pip pip-tools

clean_nats_volumes:
	$(info deleting nats volumes)
	docker volume rm nats1 nats2 nats3

create_nats_volumes:
	$(info Creating nats volumes)
	docker volume create nats1
	docker volume create nats2
	docker volume create nats3

ifndef VERSION
VERSION := dev
endif

CURRENT_BRANCH := $(shell git rev-parse --abbrev-ref HEAD)
GIT_COMMIT := $(shell git rev-parse --short HEAD)
BUILD_DATE := $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')
NOCTOOL_VERSION := $(shell git describe --tags --match 'noctool-v*' --always 2>/dev/null || echo "noctool-vdev")
NOCTOOL_LDFLAGS := -ldflags "-w -s --extldflags '-static' -X main.Version=$(NOCTOOL_VERSION) -X main.GitCommit=$(GIT_COMMIT) -X main.BuildDate=$(BUILD_DATE)"

build-noctool: ## Build the noctool binary
	$(info Building noctool)
	go build $(NOCTOOL_LDFLAGS) -o bin/noctool ./tools/noctool

check_current_branch: ## Verify current branch is main
	$(info Current branch: $(CURRENT_BRANCH))
ifeq ($(CURRENT_BRANCH),main)
	$(info On main branch)
else
ifneq ($(FORCE),true)
	$(error Not on main branch — use FORCE=true to override)
else
	$(warning Not on main branch — continuing because FORCE=true)
endif
endif

release-noctool: check_current_branch ## Tag and push a noctool release (BUMP=major|minor|patch)
	@echo "$(BUMP)" | grep -qE '^(major|minor|patch)$$' || \
		{ echo "Error: BUMP must be major, minor, or patch (got: $(BUMP))"; exit 1; }
	@if [ "$(FORCE)" != "true" ] && ! git diff --quiet HEAD 2>/dev/null; then \
		echo "Error: working tree is dirty — commit or stash changes first (use FORCE=true to override)"; exit 1; \
	fi
	@LATEST=$$(git tag -l "noctool-v*" --sort=-v:refname | grep -E '^noctool-v[0-9]+\.[0-9]+\.[0-9]+$$' | head -n1); \
	if [ -z "$$LATEST" ]; then \
		echo "No existing noctool tags found, starting at noctool-v0.0.0"; \
		LATEST="noctool-v0.0.0"; \
	fi; \
	CURRENT=$$(echo "$$LATEST" | sed 's/^noctool-v//'); \
	MAJOR=$$(echo "$$CURRENT" | cut -d. -f1); \
	MINOR=$$(echo "$$CURRENT" | cut -d. -f2); \
	PATCH=$$(echo "$$CURRENT" | cut -d. -f3); \
	case "$(BUMP)" in \
		major) MAJOR=$$((MAJOR + 1)); MINOR=0; PATCH=0 ;; \
		minor) MINOR=$$((MINOR + 1)); PATCH=0 ;; \
		patch) PATCH=$$((PATCH + 1)) ;; \
	esac; \
	NEW_TAG="noctool-v$$MAJOR.$$MINOR.$$PATCH"; \
	echo ""; \
	echo "$$LATEST -> $$NEW_TAG"; \
	echo ""; \
	if git rev-parse "$$NEW_TAG" >/dev/null 2>&1; then \
		echo "Error: tag $$NEW_TAG already exists"; exit 1; \
	fi; \
	git tag -a "$$NEW_TAG" -m "Release $$NEW_TAG"; \
	git push origin "$$NEW_TAG"; \
	echo ""; \
	echo "==> $$NEW_TAG pushed. GitHub Actions will build noctool binaries."; \
	echo ""


DOCKER_TAG_APIGW 				:= docker.sunet.se/eduseal/apigw:$(VERSION)
DOCKER_TAG_GOBUILD 				:= docker.sunet.se/eduseal/gobuild:latest
DOCKER_TAG_SEALER_SOFTHSM		:= docker.sunet.se/eduseal/sealer_softhsm:$(VERSION)
DOCKER_TAG_SEALER_LUNAHSM		:= docker.sunet.se/eduseal/sealer_lunahsm:$(VERSION)
DOCKER_TAG_VALIDATOR			:= docker.sunet.se/eduseal/validator:$(VERSION)
DOCKER_TAG_QUEUE				:= docker.sunet.se/eduseal/queue:$(VERSION)



#### Docker build
docker-build-non-pkcs11-containers: docker-build-apigw docker-build-validator docker-build-queue
docker-build: docker-build-non-pkcs11-containers docker-build-sealer-lunahsm docker-build-sealer-softhsm
docker-build-softhsm: docker-build-non-pkcs11-containers docker-build-sealer-softhsm

docker-build-apigw:
	$(info Docker building apigw with tag: $(VERSION))
	docker build --build-arg SERVICE_NAME=apigw --build-arg VERSION=$(VERSION) --tag $(DOCKER_TAG_APIGW) --file docker/apigw/Dockerfile .

docker-build-sealer-softhsm:
	$(info building docker image $(DOCKER_TAG_SEALER_SOFTHSM) )
	docker build --tag $(DOCKER_TAG_SEALER_SOFTHSM) --file docker/sealer/softhsm/Dockerfile .

docker-build-sealer-lunahsm:
	$(info building docker image $(DOCKER_TAG_SEALER_LUNAHSM) )
	docker build --tag $(DOCKER_TAG_SEALER_LUNAHSM) --file docker/sealer/lunahsm/Dockerfile .

docker-build-validator:
	$(info building docker image $(DOCKER_TAG_VALIDATOR) )
	docker build --tag $(DOCKER_TAG_VALIDATOR) --file docker/validator/Dockerfile .

docker-build-queue:
	$(info building docker image $(DOCKER_TAG_QUEUE) )
	docker build --tag $(DOCKER_TAG_QUEUE) --file docker/queue/Dockerfile .

docker-build-gobuild:
	$(info Docker Building gobuild with tag: $(VERSION))
	docker build --tag $(DOCKER_TAG_GOBUILD) --file docker/gobuild .

#### Docker push
docker-push: docker-push-apigw docker-push-sealer-lunahsm docker-push-sealer-softhsm docker-push-validator docker-push-queue
	$(info Pushing docker images)

DOCKER_IMAGES := apigw sealer_lunahsm sealer_softhsm validator queue

docker-tag:
	set -e; $(foreach i,$(DOCKER_IMAGES),docker tag docker.sunet.se/eduseal/$(i):$(VERSION) docker.sunet.se/eduseal/$(i):$(NEWTAG);)

docker-pull:
	set -e; $(foreach i,$(DOCKER_IMAGES),docker pull docker.sunet.se/eduseal/$(i):$(VERSION);)

docker-push-apigw:
	$(info Pushing docker images)
	docker push $(DOCKER_TAG_APIGW)

docker-push-sealer-softhsm:
	$(info Pushing docker image)
	docker push $(DOCKER_TAG_SEALER_SOFTHSM)

docker-push-sealer-lunahsm:
	$(info Pushing docker image)
	docker push $(DOCKER_TAG_SEALER_LUNAHSM)

docker-push-validator:
	$(info Pushing docker image)
	docker push $(DOCKER_TAG_VALIDATOR)

docker-push-queue:
	$(info Pushing docker image)
	docker push $(DOCKER_TAG_QUEUE)

docker-push-gobuild:
	$(info Pushing docker images)
	docker push $(DOCKER_TAG_GOBUILD)

clean_valkey:
	$(info Cleaning valkey volume)
	docker volume rm eduseal_valkey_data 

ci_build: docker-build docker-push
	$(info CI Build)

proto-golang: proto-status-golang proto-sealer-golang proto-validator-golang

proto-status-golang:
	protoc --proto_path=./proto/ --go-grpc_opt=module=eduseal --go_opt=module=eduseal --go_out=. --go-grpc_out=. ./proto/v1-status.proto

proto-sealer-golang:
	protoc --proto_path=./proto/ --go-grpc_opt=module=eduseal --go_opt=module=eduseal --go_out=. --go-grpc_out=. ./proto/v1-sealer.proto 

proto-validator-golang:
	protoc --proto_path=./proto/ --go-grpc_opt=module=eduseal --go_opt=module=eduseal --go_out=. --go-grpc_out=. ./proto/v1-validator.proto 

proto-python: proto-sealer-python proto-validator-python proto-python-fix-imports

proto-sealer-python:
	python -m grpc_tools.protoc --proto_path=./proto/ --python_out=./src/eduseal/sealer --grpc_python_out=./src/eduseal/sealer ./proto/v1-sealer.proto

proto-validator-python:
	python -m grpc_tools.protoc --proto_path=./proto/ --python_out=./src/eduseal/validator --grpc_python_out=./src/eduseal/validator ./proto/v1-validator.proto

proto-python-fix-imports:
	@sed -i "s/^import v1_sealer_pb2 as /import eduseal.sealer.v1_sealer_pb2 as /" ./src/eduseal/sealer/v1_sealer_pb2_grpc.py
	@sed -i "s/^import v1_validator_pb2 as /import eduseal.validator.v1_validator_pb2 as /" ./src/eduseal/validator/v1_validator_pb2_grpc.py

proto-health-python:
	python -m grpc_tools.protoc --proto_path=./proto/ --python_out=./src/eduseal/sealer --grpc_python_out=./src/eduseal/sealer ./proto/v1-status.proto

proto: proto-golang proto-python

swagger: swagger-apigw swagger-fmt

swagger-fmt:
	swag fmt

swagger-apigw:
	swag init -d internal/apigw/apiv1/ -g client.go --output docs/apigw --parseDependency --packageName docs

install-tools:
	$(info Install from apt)
	apt-get update && apt-get install -y --no-install-recommends \
		protobuf-compiler \
		libprotobuf-dev \
		netcat-openbsd

	make clean-apt-cache

	$(info Install from go)
	go install github.com/swaggo/swag/cmd/swag@latest && \
	go install google.golang.org/protobuf/cmd/protoc-gen-go@latest && \
    go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest

clean-apt-cache:
	$(info Cleaning apt cache)
	rm -rf /var/lib/apt/lists/*


diagram:
	plantuml docs/diagrams/*.puml

vscode: central-sync-install
	$(info Install APT packages)
	sudo apt-get update && sudo apt-get install -y \
		protobuf-compiler \
		netcat-openbsd \
		python3-pip \
		python3.13-venv \
		pipx \
		plantuml
	$(MAKE) tools-install
	$(info Install go packages)
	go install github.com/swaggo/swag/cmd/swag@latest && \
	go install google.golang.org/protobuf/cmd/protoc-gen-go@latest && \
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest && \
	go install golang.org/x/tools/cmd/deadcode@latest && \
	go install github.com/nats-io/nats-top@latest

	$(info Create python environment)
	python3 -m venv .venv
	. .venv/bin/activate && pip install -r requirements.txt

-include .central/common.mk
