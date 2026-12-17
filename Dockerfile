FROM golang:1.26.4-alpine AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /bin/seatflow ./cmd/server && \
    CGO_ENABLED=0 go build -trimpath -o /bin/seatflow-migrate ./cmd/migrate && \
    CGO_ENABLED=0 go build -trimpath -o /bin/seatflow-observe ./cmd/observe && \
    CGO_ENABLED=0 go build -trimpath -o /bin/seatflow-outbox ./cmd/outbox

FROM alpine:3.23 AS app
COPY --from=go-build /bin/seatflow* /usr/local/bin/
RUN mkdir -p /run/seatflow-observer && chmod 1777 /run/seatflow-observer
USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/seatflow"]

FROM node:24-alpine AS web-build
WORKDIR /web
COPY --from=frontend /package.json /package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY --from=frontend /index.html /tsconfig.json /vite.config.ts /playwright.config.ts ./
COPY --from=frontend /src ./src
COPY --from=frontend /public ./public
RUN npm run build

FROM nginx:1.30.9-alpine AS gateway
RUN mkdir -p /run/seatflow-observer && chmod 1777 /run/seatflow-observer
COPY --from=web-build /web/dist/ /usr/share/nginx/html/
COPY deployments/nginx/default.conf.template /etc/nginx/templates/default.conf.template
COPY --chmod=755 deployments/nginx/15-seatflow.sh /docker-entrypoint.d/15-seatflow.sh
ENV NGINX_ENVSUBST_FILTER=^SEATFLOW_PROXY_SECRET$
