# Roundtable. Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X roundtable/internal/chat.Version=${VERSION}" -o /roundtable ./cmd/roundtable
# The folders exist in the image, owned by the nonroot user, so new volumes start writable.
RUN mkdir -p /out/var/lib/roundtable /out/etc/roundtable && chown -R 65532:65532 /out/var /out/etc && chmod 0750 /out/var/lib/roundtable /out/etc/roundtable

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /roundtable /usr/local/bin/roundtable
COPY --from=build /out/ /
COPY LICENSE COMMERCIAL.md /usr/share/roundtable/
ENV ROUNDTABLE_DATA=/var/lib/roundtable ROUNDTABLE_KEY=/etc/roundtable/key
VOLUME ["/var/lib/roundtable", "/etc/roundtable"]
EXPOSE 80 443 8740
ENTRYPOINT ["/usr/local/bin/roundtable"]
CMD ["serve"]
