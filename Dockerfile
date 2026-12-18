# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:alpine AS prebuild

# инструменты для сборки
RUN apk add --no-cache git go bash curl jq gzip tar unzip ca-certificates make upx

WORKDIR /src
COPY patches/ /tmp/

ARG MIHOMO_VERSION

# Используем переданную версию или автоматически определяем последний stable-релиз
RUN BUILDTIME=$(date -u '+%a %b %d %H:%M:%S UTC %Y') && \
    if [ -n "$MIHOMO_VERSION" ]; then \
        TAG="$MIHOMO_VERSION"; \
    else \
        JSON="$(curl -fsSL --retry 3 --retry-delay 2 https://api.github.com/repos/MetaCubeX/mihomo/releases/latest)" && \
        TAG="$(echo "$JSON" | jq -er .tag_name)"; \
    fi && \
    test -n "$TAG" && \
    git clone --depth=1 --branch "$TAG" --single-branch https://github.com/MetaCubeX/mihomo.git /src && \
    echo "Updating version.go with TAG=${TAG} and BUILDTIME=${BUILDTIME}" && \
    sed -i "s|Version\s*=.*|Version = \"${TAG} mod\"|" constant/version.go && \
    sed -i "s|BuildTime\s*=.*|BuildTime = \"${BUILDTIME}\"|" constant/version.go

# SRC-IP-CIDR support in dns.fake-ip-filter
RUN set -eux; \
    PATCH=/tmp/mihomo-fakeip-src-ip-cidr.patch; \
    git apply --check "$PATCH"; \
    git apply "$PATCH"; \
    grep -Fq 'ShouldSkippedSrc' component/fakeip/skipper.go; \
    grep -Fq 'C.SrcIPCIDR' config/config.go; \
    git diff --check; \
    echo "Fake-IP SRC-IP-CIDR patch applied and verified"

RUN set -eux; \
    PATCH=/tmp/mihomo-skip-invalid-proxies.patch; \
    git apply --check "$PATCH"; \
    git apply "$PATCH"; \
    grep -Fq 'skip invalid proxy' adapter/provider/provider.go; \
    grep -Fq 'usable proxy (skipped' adapter/provider/provider.go; \
    git diff --check; \
    echo "Invalid proxy skip patch applied and verified"

RUN set -eux; \
    PATCH=/tmp/mihomo-happ-v2raytun-subscription-support.patch; \
    git apply --check "$PATCH"; \
    git apply "$PATCH"; \
    grep -Fq 'hpwnrFallback' component/resource/vehicle.go; \
    grep -Fq 'Fallback(error)' component/resource/fetcher.go; \
    git diff --check; \
    echo "HPWNR patch applied and verified"

# Preserve URI authentication and unique proxy names.
RUN set -eux; \
    PATCH=/tmp/mihomo-uri-parser.patch; \
    git apply --check "$PATCH"; \
    git apply "$PATCH"; \
    grep -Fq 'url.PathUnescape(auth)' common/convert/converter.go; \
    grep -Fq 'names[candidate] = 0' common/convert/converter.go; \
    git diff --check; \
    echo "URI parser fixes applied and verified"

# origin https://github.com/MetaCubeX/mihomo/pull/3326.patch
RUN set -eux; \
    PATCH=/tmp/mihomo-reality-x25519mlkem768-clienthello.patch; \
    git apply --check "$PATCH"; \
    git apply "$PATCH"; \
    grep -Fq 'BuildAddedX25519MLKEM768HandshakeState' component/tls/utls.go; \
    echo "Reality X25519MLKEM768 patch applied and verified"

RUN set -eu; \
    sed -i \
        -e 's/hello\.SessionId\[0\] = 1/hello.SessionId[0] = 26/' \
        -e 's/hello\.SessionId\[1\] = 8/hello.SessionId[1] = 3/' \
        -e 's/hello\.SessionId\[2\] = 2/hello.SessionId[2] = 27/' \
        component/tls/reality.go; \
    grep -Fq 'hello.SessionId[0] = 26' component/tls/reality.go; \
    grep -Fq 'hello.SessionId[1] = 3' component/tls/reality.go; \
    grep -Fq 'hello.SessionId[2] = 27' component/tls/reality.go; \
    echo "Reality minClientVer patch applied and verified"


# Сборка hpwnr из исходников с поддержкой HTTP-fetch и расшифровки подписок.
# Сборочные toolchain для ARM берём из зафиксированного набора musl.cc и проверяем по SHA256.
FROM --platform=$BUILDPLATFORM rust:alpine AS hpwnr-build
ARG TARGETARCH
ARG TARGETVARIANT
ARG HPWNR_REF=ccc90da2e4bbf01e29d6d8ae7cc0022b7c51c92a

RUN apk add --no-cache git curl build-base

RUN set -eux; \
    case "$TARGETARCH-$TARGETVARIANT" in \
        amd64-*) \
            HPWNR_TARGET="x86_64-unknown-linux-musl"; \
            HPWNR_ENV="x86_64_unknown_linux_musl"; \
            HPWNR_LINKER="cc"; HPWNR_CC="cc"; HPWNR_AR="ar"; \
            TOOLCHAIN_URL=""; TOOLCHAIN_SHA=""; HPWNR_CFLAGS="" ;; \
        arm64-*) \
            HPWNR_TARGET="aarch64-unknown-linux-musl"; \
            HPWNR_ENV="aarch64_unknown_linux_musl"; \
            HPWNR_LINKER="/opt/aarch64-linux-musl-cross/bin/aarch64-linux-musl-gcc"; \
            HPWNR_CC="$HPWNR_LINKER"; HPWNR_AR="/opt/aarch64-linux-musl-cross/bin/aarch64-linux-musl-ar"; \
            TOOLCHAIN_URL="https://github.com/musl-cc/musl.cc/releases/download/v0.0.1/aarch64-linux-musl-cross.tgz"; \
            TOOLCHAIN_SHA="c909817856d6ceda86aa510894fa3527eac7989f0ef6e87b5721c58737a06c38"; \
            HPWNR_CFLAGS="" ;; \
        arm-v7) \
            HPWNR_TARGET="armv7-unknown-linux-musleabihf"; \
            HPWNR_ENV="armv7_unknown_linux_musleabihf"; \
            HPWNR_LINKER="/opt/arm-linux-musleabihf-cross/bin/arm-linux-musleabihf-gcc"; \
            HPWNR_CC="$HPWNR_LINKER"; HPWNR_AR="/opt/arm-linux-musleabihf-cross/bin/arm-linux-musleabihf-ar"; \
            TOOLCHAIN_URL="https://github.com/musl-cc/musl.cc/releases/download/v0.0.1/arm-linux-musleabihf-cross.tgz"; \
            TOOLCHAIN_SHA="11e155a090789c854afb5d91e57c81f441ccdb92f7f277789c3a6d5884a68e58"; \
            HPWNR_CFLAGS="-march=armv7-a -mfloat-abi=hard" ;; \
        arm-v5) \
            HPWNR_TARGET="armv5te-unknown-linux-musleabi"; \
            HPWNR_ENV="armv5te_unknown_linux_musleabi"; \
            HPWNR_LINKER="/opt/armv5l-linux-musleabi-cross/bin/armv5l-linux-musleabi-gcc"; \
            HPWNR_CC="$HPWNR_LINKER"; HPWNR_AR="/opt/armv5l-linux-musleabi-cross/bin/armv5l-linux-musleabi-ar"; \
            TOOLCHAIN_URL="https://github.com/musl-cc/musl.cc/releases/download/v0.0.1/armv5l-linux-musleabi-cross.tgz"; \
            TOOLCHAIN_SHA="c17a278b6824f642083e6e499cd2a5a432cb0a4c662092b62e5bd716e1fa329b"; \
            HPWNR_CFLAGS="-march=armv5te -marm -mfloat-abi=soft" ;; \
        *) \
            mkdir -p /out; \
            printf 'HPWNR_SUPPORTED=0\n' > /tmp/hpwnr-build.env; \
            echo "HPWNR source build skipped for unsupported target: $TARGETARCH-$TARGETVARIANT"; \
            exit 0 ;; \
    esac; \
    if [ -n "$TOOLCHAIN_URL" ]; then \
        curl -fL --retry 3 "$TOOLCHAIN_URL" -o /tmp/hpwnr-toolchain.tgz; \
        echo "$TOOLCHAIN_SHA  /tmp/hpwnr-toolchain.tgz" | sha256sum -c -; \
        tar -xzf /tmp/hpwnr-toolchain.tgz -C /opt; \
        rm -f /tmp/hpwnr-toolchain.tgz; \
    fi; \
    rustup target add "$HPWNR_TARGET"; \
    printf "HPWNR_SUPPORTED=1\nHPWNR_TARGET='%s'\nHPWNR_ENV='%s'\nHPWNR_LINKER='%s'\nHPWNR_CC='%s'\nHPWNR_AR='%s'\nHPWNR_CFLAGS='%s'\n" \
        "$HPWNR_TARGET" "$HPWNR_ENV" "$HPWNR_LINKER" "$HPWNR_CC" "$HPWNR_AR" "$HPWNR_CFLAGS" \
        > /tmp/hpwnr-build.env

WORKDIR /src
RUN . /tmp/hpwnr-build.env && \
    if [ "$HPWNR_SUPPORTED" = "1" ]; then \
        git clone --depth=1 --no-checkout https://github.com/wiktorbgu/hpwnr.git . && \
        git fetch --depth=1 origin "$HPWNR_REF" && \
        git checkout --detach FETCH_HEAD; \
    else \
        mkdir -p /out; \
    fi

RUN --mount=type=cache,id=hpwnr-cargo-registry,target=/usr/local/cargo/registry,sharing=locked \
    --mount=type=cache,id=hpwnr-cargo-git,target=/usr/local/cargo/git,sharing=locked \
    --mount=type=cache,id=hpwnr-target-${TARGETARCH}-${TARGETVARIANT},target=/src/target,sharing=locked \
    set -eux; \
    . /tmp/hpwnr-build.env; \
    mkdir -p /out; \
    if [ "$HPWNR_SUPPORTED" != "1" ]; then exit 0; fi; \
    CARGO_TARGET_ENV=$(printf '%s' "$HPWNR_TARGET" | tr '[:lower:]-' '[:upper:]_'); \
    export "CARGO_TARGET_${CARGO_TARGET_ENV}_LINKER=$HPWNR_LINKER"; \
    export "CC_${HPWNR_ENV}=$HPWNR_CC"; \
    export "AR_${HPWNR_ENV}=$HPWNR_AR"; \
    if [ -n "$HPWNR_CFLAGS" ]; then export "CFLAGS_${HPWNR_ENV}=$HPWNR_CFLAGS"; fi; \
    cargo build --release --locked --bin hpwnr --target "$HPWNR_TARGET"; \
    cp "target/$HPWNR_TARGET/release/hpwnr" /out/hpwnr; \
    chmod 0755 /out/hpwnr
  

FROM --platform=$BUILDPLATFORM prebuild AS build
ARG TARGETPLATFORM \
    TARGETARCH \
    TARGETOS \
    TARGETVARIANT

# сборка mihomo с исправлениями
ARG WITH_GVISOR=0

WORKDIR /src

ENV GOCACHE=/var/cache/go-build \
    GOMODCACHE=/go/pkg/mod \
    GOTMPDIR=/var/tmp/go-tmp \
    GOFLAGS="-modcacherw"

# Сборка mihomo для целевой архитектуры
RUN --mount=type=cache,id=mihomo-go-mod,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,id=mihomo-go-build,target=/var/cache/go-build \
    mkdir -p "$GOTMPDIR" && \
    echo "Building for $TARGETARCH $TARGETVARIANT" && \
    BUILD_TAGS="" && \
    if [ "$WITH_GVISOR" = "1" ]; then BUILD_TAGS="with_gvisor"; fi && \
    echo "Build tags: $BUILD_TAGS" && \
    if [ "$TARGETARCH" = "arm" ]; then \
        export GOARCH=arm; \
        if [ "$TARGETVARIANT" = "v5" ]; then export GOARM=5; \
        elif [ "$TARGETVARIANT" = "v7" ]; then export GOARM=7; fi; \
    else \
        export GOARCH=$TARGETARCH; \
    fi && \
    export GOOS=$TARGETOS && CGO_ENABLED=0 go build -v -tags "$BUILD_TAGS" -trimpath -ldflags "-w -s -buildid=" -o /src/mihomo .

WORKDIR /tmp

RUN apk add --no-cache ca-certificates \
    && update-ca-certificates

#make work structure
RUN mkdir -p build/usr/bin build/etc build/etc/ssl/certs && \
    cp /etc/ssl/certs/ca-certificates.crt /tmp/build/etc/ssl/certs/ && \
    mv /src/mihomo build/usr/bin/mihomo

COPY entrypoint.sh build/
COPY mihomo-fs build/

# Копируем hpwnr, собранный из исходников для целевой архитектуры.
COPY --from=hpwnr-build /out/ /tmp/build/usr/bin/
RUN upx --best --lzma /tmp/build/usr/bin/hpwnr


ARG UPX=0

# Сжимаем готовые ELF-бинарники UPX
RUN set -eux; \
    UPX_ENABLED="$UPX"; \
    unset UPX; \
    if [ "$UPX_ENABLED" = "1" ]; then \
        for BIN in /tmp/build/usr/bin/mihomo; do \
            if [ -f "$BIN" ]; then \
                echo "=== Before UPX: $BIN ==="; \
                ls -lh "$BIN"; \
                upx --best --lzma "$BIN"; \
                upx -t "$BIN"; \
                echo "=== After UPX: $BIN ==="; \
                ls -lh "$BIN"; \
            fi; \
        done; \
    else \
        echo "UPX compression disabled (UPX=$UPX_ENABLED)"; \
    fi

# FINAL IMAGE
FROM wiktorbgu/mikrotik-base

COPY --from=build /tmp/build/ /

# DISABLE_NFTABLES нужна именно для михомо
ENV DISABLE_NFTABLES=1 \
    CONFIG="default_config.yaml" \
    WORKDIR="/etc/mihomo" \
    HEALTH_CHECK_ENABLE="true" \
    HEALTH_CHECK_URL="https://www.gstatic.com/generate_204" \
    HEALTH_CHECK_INTERVAL=300 \
    HEALTH_CHECK_TIMEOUT=5000 \
    HEALTH_CHECK_LAZY="true" \
    HEALTH_CHECK_EXPECTED_STATUS=204 \
    TOLERANCE=15 \
    GROUP_TOLERANCE=15 \
    GROUP_INTERVAL=60 \
    GROUP_EMPTY_FALLBACK="REJECT" \
    MIXED_PORT=1080 \
    UI_PORT=9090 \
    EXTERNAL_CONTROLLER_ADDRESS="0.0.0.0" \
    TUN_STACK="mips" \
    TUN_INET4_ADDRESS="198.19.0.1/30" \
    TUN_INET6_ADDRESS="fdfe:dcba:9876::1/126" \
    TUN_AUTO_REDIRECT="true" \
    TUN_AUTO_DETECT_INTERFACE="true" \
    TUN_AUTO_ROUTE="true" \
    TUN_DISABLE_ICMP_FORWARDING="true" \
    EXTERNAL_UI_PATH="ui" \
    IPV6="true" \
    IP_VERSION="dual" \
    PROVIDER_INTERVAL=3600 \
    DNS_ENABLE="true" \
    DNS_USE_SYSTEM_HOSTS="true" \
    DNS_CACHE_ALGORITHM="arc" \
    DNS_PREFER_H3="false" \
    DNS_LISTEN="0.0.0.0:53" \
    DNS_ENHANCED_MODE="fake-ip" \
    DNS_FAKE_IP_RANGE="198.18.0.0/15" \
    DNS_FAKE_IP_TTL=1 \
    DNS_BOOTSTRAP="system" \
    DNS="system" \
    DNS_DEFAULT_NAMESERVER="\$DNS_BOOTSTRAP" \
    DNS_NAMESERVER="\$DNS" \
    DNS_PROXY_SERVER_NAMESERVER="\$DNS" \
    DNS_RESPECT_RULES="true" \
    DNS_FAKE_IP_FILTER_MODE="blacklist" \
    TCP_CONCURRENT="true" \
    KEEP_ALIVE_IDLE=60 \
    KEEP_ALIVE_INTERVAL=30 \
    FIND_PROCESS_MODE="off" \
    STORE_SELECTED="true" \
    UNIFIED_DELAY="true" \
    LOADBALANCE_STRATEGY="consistent-hashing"

RUN chmod +x /entrypoint.sh

ENTRYPOINT ["tini", "--", "/entrypoint.sh"]