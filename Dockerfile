# bambuctl serve のイメージ。Bambu Studio は入れず、Pod の起動時に
# init container が `bambuctl slicer fetch` で /slicer に取ってきます(docs/design.md 14 章)。
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -tags serve -ldflags "-s -w -X main.version=${VERSION}" -o /out/bambuctl .

FROM ubuntu:24.04
# Bambu Studio(Ubuntu 24.04 版の AppImage)が画面なしでスライスするのに要るライブラリと、
# リポジトリを見張る git。
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates git \
      libgtk-3-0t64 libwebkit2gtk-4.1-0 libsecret-1-0 \
      libgl1 libegl1 libglu1-mesa libosmesa6 \
      libgstreamer1.0-0 libgstreamer-plugins-base1.0-0 \
      fonts-dejavu-core \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 10001 --user-group --create-home --home-dir /home/bambuctl bambuctl
COPY --from=build /out/bambuctl /usr/local/bin/bambuctl
ENV HOME=/home/bambuctl LANG=C.UTF-8
USER 10001:10001
WORKDIR /home/bambuctl
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/bambuctl"]
CMD ["serve", "-config", "/etc/bambuctl/config.yaml"]
