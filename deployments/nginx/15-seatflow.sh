#!/bin/sh
set -eu
case "${SEATFLOW_PROXY_SECRET:-}" in
    ''|*[!A-Za-z0-9_-]*)
        echo "SEATFLOW_PROXY_SECRET 不能为空且仅允许字母、数字、下划线和连字符" >&2
        exit 1
        ;;
esac
if [ "${#SEATFLOW_PROXY_SECRET}" -lt 32 ] || [ "${#SEATFLOW_PROXY_SECRET}" -gt 128 ]; then
    echo "SEATFLOW_PROXY_SECRET 须为 32 到 128 字符" >&2
    exit 1
fi

: > /etc/nginx/seatflow-observer.conf
if [ "${SEATFLOW_GATEWAY_METRICS:-false}" = true ]; then
    cat > /etc/nginx/seatflow-observer.conf <<'NGINX'
access_log /var/log/nginx/access.log combined;
access_log syslog:server=unix:/run/seatflow-observer/gateway.sock,tag=seatflow_gateway,nohostname seatflow_gateway if=$seatflow_api;
NGINX
fi
