import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import { createInstance } from "i18next";

import { productMessageText } from "../src/apiError.ts";

// A member's storage stall warning (ADR 0125) says the problem, the tier that
// covers it and the steps to it; the server sends the steps as a list and
// the reader sees them in order.

async function textFor(lng: "en" | "zh", code: string, params: Record<string, unknown>) {
  const i18n = createInstance();
  const common = JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lng}/common.json`, import.meta.url), "utf8"));
  await i18n.init({ lng, resources: { [lng]: { common } }, defaultNS: "common", interpolation: { escapeValue: false } });
  return productMessageText((key, options) => i18n.t(key, options), { code, params, message: "fallback" });
}

const base = { tier: "slow-storage", election_timeout_ms: 750, threshold_ms: 600, log_write_max_ms: 2252, loop_late_max_ms: 1580, over_minutes: 12, window_minutes: 15 };

test("a tier to go to is named with the steps to it", async () => {
  const params = { ...base, suggested_tier: "slow-storage@190ms", steps: ["slow-storage@160ms", "slow-storage@190ms"] };
  assert.equal(await textFor("en", "CLUSTER_STALLS_EXCEED_TIER", params),
    "In 12 of the last 15 minutes this member's database stalled for longer than storage tier slow-storage allows (600 ms, its 750 ms election timeout ÷ 1.25): log writes took up to 2252 ms and its main loop ran up to 1580 ms late. While it leads, or when the other members stall at the same time, such a stall makes the database leader step down. The tier needed is slow-storage@190ms: on each member in turn run cluster-storage-tier --set and restart it, going through slow-storage@160ms → slow-storage@190ms; or stop every member and use --offline to go to slow-storage@190ms at once.");
  assert.equal(await textFor("zh", "CLUSTER_STALLS_EXCEED_TIER", params),
    "本成员的数据库最近 15 分钟里有 12 分钟停顿超过存储档位 slow-storage 能容忍的 600 毫秒（选举超时 750 毫秒 ÷ 1.25）：日志写最长 2252 毫秒，主循环最多晚到 1580 毫秒。本成员是 leader 时，或其他成员同时停顿时，这样的停顿会让数据库 leader 让位。最终需要 slow-storage@190ms：逐个成员执行 cluster-storage-tier --set 并重启，依次换到 slow-storage@160ms → slow-storage@190ms；或停止全部成员后加 --offline 一次换到 slow-storage@190ms。");
});

test("a recorded tier that covers the stalls asks for a restart only", async () => {
  const text = await textFor("en", "CLUSTER_STALLS_TIER_RECORDED", { ...base, recorded_tier: "slow-storage@190ms" });
  assert.match(text, /It already records storage tier slow-storage@190ms, which covers that; restart it to run that tier\.$/);
});

test("stalls longer than any tier name the limit and no tier", async () => {
  const text = await textFor("zh", "CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER", { ...base, log_write_max_ms: 2543, limit_ms: 2400 });
  assert.match(text, /日志写最长 2543 毫秒，主循环最多晚到 1580 毫秒，超过了任何档位能容忍的 2400 毫秒。请把本成员的数据目录迁到更快的存储上/);
});
