.PHONY: build test vet fmt run check-env docker-build docker-up docker-down ssl-setup ssl-renew clean

APP := mailcas
GO ?= go
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

## 编译二进制（注入版本信息；唯一第三方依赖为 MySQL 驱动，wecom_oauth 模式用）
build:
	$(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(APP) .

## 运行全部单元测试
test:
	$(GO) test -v ./...

## 静态检查
vet:
	$(GO) vet ./...

## 格式化源码
fmt:
	$(GO) fmt ./...

## 本地运行（需先准备 .env；逐行解析注入环境变量，
## 不用 `. ./.env` 整体 source——DSN 值里的 tcp(...) 括号会被 shell 当语法，
## 导致该行之后所有变量静默丢失）
run:
	@test -f .env || { echo "缺少 .env，请先 cp .env.example .env 并填写真实值"; exit 1; }
	@set -a; \
	while IFS='=' read -r k v; do \
	  case "$$k" in [A-Za-z_]*) export "$$k=$$(printf '%s' "$$v" | tr -d '\r')" ;; esac; \
	done < .env; \
	set +a; \
	$(GO) run .

## 构建 Docker 镜像（注入版本信息）
docker-build:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(APP):latest .

## 启动容器（需先准备 .env）
docker-up:
	docker compose up -d

## 停止容器
docker-down:
	docker compose down

## 一键申请 Let's Encrypt 证书并启用 Nginx/Certbot 自动 HTTPS（见 docs/02）
ssl-setup:
	./scripts/ssl-setup.sh

## 手动触发证书续期并 reload nginx（常驻容器已自动续期）
ssl-renew:
	./scripts/ssl-renew.sh

## 检查 .env 必填项是否已填写（不含真实密钥校验）
check-env:
	@test -f .env || { echo "缺少 .env，请先 cp .env.example .env"; exit 1; }
	@for k in PUBLIC_BASE_URL CAS_BASE_URL FALLBACK_URL WXWORK_CORPID WXWORK_CONTACT_SECRET EXMAIL_CORPID EXMAIL_LOGIN_SECRET; do \
	  grep -qE "^$$k=.+" .env || { echo "缺少必填项 $$k"; exit 1; }; \
	done
	@if grep -qE '^([A-Z_]+)=请填写' .env; then echo ".env 中仍有「请填写」占位符，请先填真实值"; exit 1; fi
	@if grep -qE '^(WXWORK_CORPID|EXMAIL_CORPID)=ww_xxxx' .env; then echo ".env 中 corpid 仍为占位符 ww_xxxxxxxxxxxx，请填写真实 corpid"; exit 1; fi
	@if grep -qE '^MAIL_RESOLVER=wecom[[:space:]]*$$' .env; then \
	  : ; \
	elif grep -qE '^MAIL_RESOLVER=external_db[[:space:]]*$$' .env; then \
	  for k in EXT_DB_DSN EXT_MAIL_ALLOW_DOMAINS WXWORK_AGENTID; do \
	    grep -qE "^$$k=.+" .env || { echo "external_db 模式缺少必填项 $$k"; exit 1; }; \
	  done; \
	  if grep -qE '^EXT_DB_DSN=.*请填写' .env; then echo "EXT_DB_DSN 仍含「请填写」占位符"; exit 1; fi; \
	  if ! grep -qE '^EXT_DB_DSN=[^#]*/[^/?]+' .env; then \
	    echo "EXT_DB_DSN 必须指定数据库名（例如 /portal8）"; exit 1; \
	  fi; \
	  if grep -qE '^EXT_DB_DSN=[^#]*[?&]parseTime' .env; then \
	    echo "提示：EXT_DB_DSN 不需要 parseTime（external_db 模式不读 DATETIME 列），可移除以免混淆"; \
	  fi; \
	else \
	  for k in MYSQL_DSN WXWORK_AGENTID; do \
	    grep -qE "^$$k=.+" .env || { echo "wecom_oauth 模式（默认）缺少必填项 $$k"; exit 1; }; \
	  done; \
	  if grep -qE '^MYSQL_DSN=.*请填写' .env; then echo "MYSQL_DSN 仍含「请填写」占位符"; exit 1; fi; \
	  if ! grep -qE '^MYSQL_DSN=[^#]*[?&]parseTime=true' .env; then \
	    echo "MYSQL_DSN 必须包含 parseTime=true（服务启动时也会强制校验，缺失会拒绝启动）"; exit 1; \
	  fi; \
	fi
	@if grep -qE '^COMPOSE_PROFILES=[^#]*mysql' .env; then \
	  for k in MYSQL_PASSWORD MYSQL_ROOT_PASSWORD; do \
	    grep -qE "^$$k=.+" .env || { echo "已启用 mysql profile，但缺少 $$k"; exit 1; }; \
	    if grep -qE "^$$k=.*请填写" .env; then echo "$$k 仍含「请填写」占位符"; exit 1; fi; \
	  done; \
	fi
	@echo "必填项检查通过"

## 清理编译产物
clean:
	rm -f $(APP)
