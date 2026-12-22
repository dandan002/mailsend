FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /mailsend ./cmd/mailsend

FROM alpine:3.22
RUN adduser -D -u 10001 mailsend && mkdir /data && chown mailsend /data
COPY --from=build /mailsend /usr/local/bin/mailsend
USER mailsend
ENV MAILSEND_DATA_DIR=/data
VOLUME /data
EXPOSE 8080 2525
HEALTHCHECK --interval=10s --timeout=5s --start-period=10s CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["mailsend"]
CMD ["serve"]
