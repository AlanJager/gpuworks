import assert from "node:assert/strict";
import { test } from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { timeoutSignal } from "../src/abortSignals.ts";

test("the signal follows its parent's abort and reason", () => {
  const parent = new AbortController();
  const signal = timeoutSignal(parent.signal, 60_000);
  assert.equal(signal.aborted, false);
  parent.abort("navigated away");
  assert.equal(signal.aborted, true);
  assert.equal(signal.reason, "navigated away");
});

test("an already aborted parent gives an aborted signal", () => {
  const parent = new AbortController();
  parent.abort("gone");
  const signal = timeoutSignal(parent.signal, 60_000);
  assert.equal(signal.aborted, true);
  assert.equal(signal.reason, "gone");
});

test("the signal times out with a TimeoutError while the parent stays open", async () => {
  const parent = new AbortController();
  const signal = timeoutSignal(parent.signal, 10);
  // AbortSignal.timeout alone does not keep Node's event loop alive.
  await assert.rejects(delay(5_000, undefined, { signal }), { name: "AbortError" });
  assert.equal((signal.reason as DOMException).name, "TimeoutError");
  assert.equal(parent.signal.aborted, false);
});

test("it works where AbortSignal.any is missing, as in Chrome 109", () => {
  const any = Object.getOwnPropertyDescriptor(AbortSignal, "any");
  Reflect.deleteProperty(AbortSignal, "any");
  try {
    const parent = new AbortController();
    const signal = timeoutSignal(parent.signal, 60_000);
    parent.abort();
    assert.equal(signal.aborted, true);
  } finally {
    if (any) Object.defineProperty(AbortSignal, "any", any);
  }
});
