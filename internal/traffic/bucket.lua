-- 先核对全部桶，再统一扣减。拒绝不创建键，也不续期。
local now = redis.call('TIME')
local ms = now[1] * 1000 + math.floor(now[2] / 1000)
local stamp = {}
local balance = {}
local wait = 0
for i, key in ipairs(KEYS) do
    local j = (i - 1) * 3
    local rate = tonumber(ARGV[j+1])
    local cap = tonumber(ARGV[j+2]) * 1000
    local old = redis.call('HMGET', key, 'ms', 'balance')
    local previous = tonumber(old[1]) or ms
    local tokens = tonumber(old[2]) or cap
    stamp[i] = math.max(ms, previous)
    balance[i] = math.min(cap, tokens + (stamp[i] - previous) * rate)
    if balance[i] < 1000 then
        wait = math.max(wait, math.ceil((1000 - balance[i]) / rate))
    end
end
if wait > 0 then
    return wait
end
for i, key in ipairs(KEYS) do
    redis.call('HSET', key, 'ms', stamp[i], 'balance', balance[i] - 1000)
    redis.call('PEXPIRE', key, ARGV[(i - 1) * 3 + 3])
end
return 0
