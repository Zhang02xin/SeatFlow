#!/bin/sh
set -eu
case "${SEATFLOW_METRICS_TOKEN:-}" in
    ''|*[!A-Za-z0-9_-]*) echo '必须配置安全的 SEATFLOW_METRICS_TOKEN' >&2; exit 1 ;;
esac
if [ "${#SEATFLOW_METRICS_TOKEN}" -lt 32 ] || [ "${#SEATFLOW_METRICS_TOKEN}" -gt 128 ]; then
    echo 'SEATFLOW_METRICS_TOKEN 须为 32 至 128 位' >&2
    exit 1
fi
umask 077
printf '%s' "$SEATFLOW_METRICS_TOKEN" > /tmp/seatflow-token
unset SEATFLOW_METRICS_TOKEN
exec /bin/prometheus --config.file=/etc/seatflow/prometheus.yaml --storage.tsdb.path=/prometheus \
    --storage.tsdb.retention.time=7d --storage.tsdb.retention.size=512MB
