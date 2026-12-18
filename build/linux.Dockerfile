FROM golang:1.26-trixie AS go

FROM debian:sid
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update -qq \
 && apt-get install -y -qq clang-21 lld-21 binutils-x86-64-linux-gnu libc6-dev-amd64-cross libgcc-15-dev-amd64-cross ca-certificates >/dev/null
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
