# v8go needs Chromium's libc++ headers: -nostdinc++ can't go in #cgo directives.
export CGO_CXXFLAGS := -nostdinc++
export GOPROXY := https://proxy.golang.org,direct

loc: *.go go.mod
	go build -o loc .

run: loc
	./loc

.PHONY: run

# Static linux/amd64 binary for the agents host (needs clang 21+ for v8go's
# libc++ headers, hence debian:sid). Runs on any arm64 Docker, e.g. colima.
linux:
	docker build --platform linux/arm64 -q -t loc-xbuild -f build/linux.Dockerfile build
	mkdir -p out
	docker run --rm --platform linux/arm64 -v "$(CURDIR)":/src -v "$(CURDIR)/out":/out -w /src \
	  -e GOPROXY=$(GOPROXY) -e GOOS=linux -e GOARCH=amd64 -e CGO_ENABLED=1 \
	  -e CC="clang-21 --target=x86_64-linux-gnu" -e CXX="clang++-21 --target=x86_64-linux-gnu" \
	  -e CGO_LDFLAGS="-fuse-ld=lld -static -nostdlib++" -e CGO_CXXFLAGS=-nostdinc++ \
	  loc-xbuild go build -tags netgo,osusergo -trimpath -ldflags "-linkmode external" -o /out/loc .

.PHONY: linux
