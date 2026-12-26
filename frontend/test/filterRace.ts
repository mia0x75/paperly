import { assert, assertIncludes, assertNotIncludes } from "./assert";
import { flush, type MountResult } from "./mount";

export async function checkFilterRace(
  r: MountResult, actions: [() => void, () => void, () => void],
  stale: unknown, latest: unknown, loading: () => boolean,
): Promise<void> {
  const original = globalThis.fetch;
  const old = Promise.withResolvers<Response>();
  const failed = Promise.withResolvers<Response>();
  const current = Promise.withResolvers<Response>();
  const pending = [old, failed, current];
  globalThis.fetch = (() => pending.shift()!.promise) as unknown as typeof fetch;
  try {
    for (const action of actions) {
      action();
      await flush();
    }
    failed.resolve(Response.json({ code: 50000, message: "旧筛选失败" }));
    await flush();
    const stillLoading = loading();
    const pendingText = r.text;
    current.resolve(Response.json({ code: 0, data: latest }));
    await flush();
    old.resolve(Response.json({ code: 0, data: stale }));
    await flush();
    assertIncludes(r.text, "最新结果", "保留最新筛选结果");
    assertNotIncludes(pendingText, "旧筛选失败", "忽略过期错误");
    assert(stillLoading && !loading(), "仅当前请求能结束加载");
  } finally {
    globalThis.fetch = original;
  }
}
