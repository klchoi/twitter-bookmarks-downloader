# tbd on Fune (owner: The Deep). Builds this checkout; go.mod needs Go >= 1.25.
FROM golang:1.26-alpine3.23 AS builder
RUN apk add --no-cache gcc musl-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# mattn/go-sqlite3 needs cgo
RUN CGO_ENABLED=1 go build -ldflags="-w -s" -o /tbd .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /tbd /usr/local/bin/tbd
# tbd writes bookmarks.db, logs and media/ in its working folder.
WORKDIR /data
EXPOSE 41008
# umask 000: media files 666, like the rest of share choi, so SMB can delete them.
ENTRYPOINT ["/bin/sh", "-c", "umask 000 && exec /usr/local/bin/tbd"]
