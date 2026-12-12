#!/bin/sh
# 仓库根目录执行。每次运行使用压测工具生成的独立网络、数据库与临时卷。
set -eu
out=${1:?请指定新的报告目录}
mkdir -p "$out"
out=$(cd "$out" && pwd)
base=$(mktemp -d)
git archive b7cd9e0 | tar -x -C "$base"
# 只清理本脚本新建的只读历史源码副本。
trap 'rm -rf -- "$base"' EXIT
run_phase() {
  label=$1
  shift
  if [ -s "$out/$label.json" ]; then
    printf '跳过已有结果 %s\n' "$label"
    return
  fi
  if go run ./tests/load -warmup=3s -duration=10s -max-open=40 -max-idle=40 "$@" > "$out/$label.json.partial"; then
    mv "$out/$label.json.partial" "$out/$label.json"
  else
    return 1
  fi
}
(cd "$base" && run_phase v28 -mixed-only -rounds=3 -concurrency=8 -pay-shows=12)
run_phase current -mixed-only -rounds=3 -concurrency=8 -pay-shows=12
run_phase direct -hot-read -rounds=3 -concurrency=16
run_phase cached -hot-read -rounds=3 -concurrency=16 -redis
run_phase steps -redis -rate-mode=redis -concurrency=4,12,32,64 -rounds=3 -pay-shows=12
for round in 1 2 3; do
  modes="off redis"
  if [ "$round" = 2 ]; then modes="redis off"; fi
  for mode in $modes; do
    run_phase "$mode-$round" -redis -protection -rate-mode="$mode" -concurrency=96 -burst-qps=7200
  done
done
