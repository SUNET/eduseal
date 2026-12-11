.PHONY : docker-build docker-push docker-tag docker-pull release-noctool check_current_branch

COMPOSE_FILES		= docker-compose.yaml

NAME 					:= eduseal
LDFLAGS                 := -ldflags "-w -s --extldflags '-static'"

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
DOCKER_TAG_QUEUE				:= docker.sunet.se/eduseal/queue:$(VERSION)



#### Docker build
docker-build-non-pkcs11-containers: docker-build-apigw docker-build-queue
docker-build: docker-build-non-pkcs11-containers docker-build-sealer-lunahsm docker-build-sealer-softhsm
docker-build-softhsm: docker-build-non-pkcs11-containers docker-build-sealer-softhsm

docker-build-apigw:
	$(info Docker building apigw with tag: $(VERSION))
	docker build --build-arg SERVICE_NAME=apigw --build-arg VERSION=$(VERSION) --tag $(DOCKER_TAG_APIGW) --file docker/apigw/Dockerfile .

docker-build-sealer-softhsm:
	$(info building docker image $(DOCKER_TAG_SEALER_SOFTHSM) )
	DOCKER_BUILDKIT=1 docker build --build-arg VERSION=$(VERSION) --tag $(DOCKER_TAG_SEALER_SOFTHSM) --file docker/sealer/softhsm/Dockerfile .

docker-build-sealer-lunahsm:
	$(info building docker image $(DOCKER_TAG_SEALER_LUNAHSM) )
	DOCKER_BUILDKIT=1 docker build --build-arg VERSION=$(VERSION) --tag $(DOCKER_TAG_SEALER_LUNAHSM) --file docker/sealer/lunahsm/Dockerfile .

docker-build-queue:
	$(info building docker image $(DOCKER_TAG_QUEUE) )
	docker build --tag $(DOCKER_TAG_QUEUE) --file docker/queue/Dockerfile .

docker-build-gobuild:
	$(info Docker Building gobuild with tag: $(VERSION))
	docker build --tag $(DOCKER_TAG_GOBUILD) --file docker/gobuild .

#### Docker push
docker-push: docker-push-apigw docker-push-sealer-lunahsm docker-push-sealer-softhsm docker-push-queue
	$(info Pushing docker images)

DOCKER_IMAGES := apigw sealer_lunahsm sealer_softhsm queue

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

swagger: swagger-apigw swagger-fmt

swagger-fmt:
	swag fmt

swagger-apigw:
	swag init -d internal/apigw/apiv1/ -g client.go --output docs/apigw --parseDependency --packageName docs

install-tools:
	$(info Install from apt)
	apt-get update && apt-get install -y --no-install-recommends \
		netcat-openbsd

	make clean-apt-cache

	$(info Install from go)
	go install github.com/swaggo/swag/cmd/swag@latest

clean-apt-cache:
	$(info Cleaning apt cache)
	rm -rf /var/lib/apt/lists/*


diagram:
	plantuml docs/diagrams/*.puml

vscode: central-sync-install
	$(info Install APT packages)
	sudo apt-get update && sudo apt-get install -y \
		netcat-openbsd \
		plantuml
	$(MAKE) tools-install
	$(info Install go packages)
	go install github.com/swaggo/swag/cmd/swag@latest && \
	go install golang.org/x/tools/cmd/deadcode@latest && \
	go install github.com/nats-io/nats-top@latest

-include .central/common.mk
