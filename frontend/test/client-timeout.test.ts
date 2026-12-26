/**
 * test/client-timeout.test.ts -- client.request timeout behavior.
 *
 * request() races fetch against a timeout via AbortController: a hung request
 * must surface as ApiError(code 60002, timeout text), never hang forever and
 * never leak a raw AbortError. Normal (fast) requests must be unaffected.
 */
import { assert, assertEqual, type TestSuite } from "./assert";
import { resetDOM } from "./setup";
import { downloadBackup } from "../src/api/settings";
import { apiGet, fetchBlob, fetchBytes, ApiError, BLOB_TIMEOUT_MS, DEFAULT_TIMEOUT_MS, UPLOAD_TIMEOUT_MS } from "../src/api/client";

/** fetch stub that hangs forever unless aborted (respects AbortSignal like real fetch). */
function stubHangingFetch(): void {
  (globalThis as Record<string, unknown>).fetch = (
    _input: unknown,
    init?: RequestInit,
  ) =>
    new Promise((_resolve, reject) => {
      init?.signal?.addEventListener("abort", () => {
        reject(new DOMException("This operation was aborted", "AbortError"));
      });
    });
}

/** fetch stub that resolves immediately with a success envelope. */
function stubFastFetch(): void {
  (globalThis as Record<string, unknown>).fetch = async () => ({
    ok: true,
    status: 200,
    json: async () => ({ code: 0, data: { ok: true } }),
    blob: async () => new Blob(),
  });
}

const suite: TestSuite = {
  name: "client（请求超时）",
  cases: [
    ["悬挂请求在超时后抛 ApiError(60002)，而非永远等待", async () => {
      resetDOM();
      stubHangingFetch();
      let thrown: ApiError | null = null;
      try {
        await apiGet("/kids", undefined, 30);
      } catch (e) {
        thrown = e instanceof ApiError ? e : null;
      }
      assert(thrown !== null, "超时应抛 ApiError");
      assertEqual(thrown?.code, 60002, "超时码应为 60002（与 40100/60001 区分）");
      assert((thrown?.message ?? "").length > 0, "应有可读的超时文案，而非 AbortError 原文");
      assert(!(thrown?.message ?? "").includes("abort"), "不得泄漏 AbortError 原文");
    }],

    ["正常请求不受超时影响（timer 在响应后清理）", async () => {
      resetDOM();
      stubFastFetch();
      const data = await apiGet<{ ok: boolean }>("/kids", undefined, 5000);
      assertEqual(data.ok, true, "快请求应正常解包，不受超时逻辑干扰");
    }],

    ["默认超时与上传超时常量符合约定（30s / 5min）", () => {
      assertEqual(DEFAULT_TIMEOUT_MS, 30_000, "默认 JSON 超时应为 30 秒");
      assertEqual(UPLOAD_TIMEOUT_MS, 5 * 60_000, "上传超时应为 5 分钟");
    }],

    ["fetchBlob 悬挂同样超时为 ApiError(60002)", async () => {
      resetDOM();
      stubHangingFetch();
      let thrown: ApiError | null = null;
      try {
        await fetchBlob("/pages/7/file", 30);
      } catch (e) {
        thrown = e instanceof ApiError ? e : null;
      }
      assert(thrown !== null, "图片流超时应抛 ApiError");
      assertEqual(thrown?.code, 60002, "超时码应为 60002");
      assert(!(thrown?.message ?? "").includes("abort"), "不得泄漏 AbortError 原文");
    }],

    ["收到响应头后，JSON 和图片正文仍受超时限制，备份流可继续传输", async () => {
      resetDOM();
      let aborted = false;
      let status = 200;
      (globalThis as Record<string, unknown>).fetch = async (_: unknown, init: RequestInit) =>
        new Response(new ReadableStream({
          start(controller) {
            const timer = setTimeout(() => controller.close(), 100);
            init.signal?.addEventListener("abort", () => {
              aborted = true;
              clearTimeout(timer);
              controller.error(new DOMException("Aborted", "AbortError"));
            });
          },
        }), { status });
      for (status of [200, 401]) {
        for (const read of [() => apiGet("/kids", undefined, 20), () => fetchBlob("/pages/7/file", 20)]) {
          aborted = false;
          const result = await read().catch((e: unknown) => e);
          assert(aborted, "超时应中断响应体读取");
          assert(result instanceof ApiError && result.code === 60002, "应转换为超时错误");
        }
      }
      status = 200;
      aborted = false;
      const backup = await fetchBytes("/admin/backups/paperly_1.db/download", 20);
      await backup.arrayBuffer();
      assert(!aborted, "备份流不应被图片超时中断");
    }],

    ["备份正文停滞时取消请求，持续传输时重置时限", async () => {
      resetDOM();
      for (const mode of ["pipe", "blob", "active"]) {
        let aborted = false;
        globalThis.fetch = (async (_: unknown, init: RequestInit) => new Response(new ReadableStream({
          start(controller) {
            init.signal?.addEventListener("abort", () => { aborted = true; });
            const timer = setInterval(() => controller.enqueue(new Uint8Array([1])), 10);
            if (mode !== "active") clearInterval(timer);
            const end = setTimeout(() => { clearInterval(timer); controller.close(); }, 120);
            init.signal?.addEventListener("abort", () => { clearTimeout(end); clearInterval(timer); });
          },
        }))) as typeof fetch;
        const response = await fetchBytes("/backup", 500, 50);
        const result = await (mode === "pipe" ? response.body!.pipeTo(new WritableStream()) : response.blob()).catch((e: unknown) => e);
        assertEqual(aborted, mode !== "active", mode);
        if (mode === "active") assert(result instanceof Blob && result.size > 0, "持续下载完成");
        else assert(result instanceof ApiError && result.code === 60002, "正文超时提示");
      }
    }],

    ["下载备份允许服务器在发送响应头前校验十分钟", async () => {
      resetDOM();
      const timer = globalThis.setTimeout;
      const fetch = globalThis.fetch;
      let timeout = 0;
      try {
        stubHangingFetch();
        globalThis.setTimeout = new Proxy(timer, {
          apply(target, self, args) {
            timeout = args[1];
            return Reflect.apply(target, self, [args[0], 0]);
          },
        });
        const err = await downloadBackup("paperly_1.db").catch((e: unknown) => e);
        assert(err instanceof ApiError && err.code === 60002, "校验超时应可识别");
        assertEqual(timeout, 600_000, "备份校验等待时间");
      } finally {
        globalThis.setTimeout = timer;
        globalThis.fetch = fetch;
      }
    }],

    ["fetchBlob 正常返回 Blob 不受影响 + 60s 默认", async () => {
      resetDOM();
      stubFastFetch();
      const blob = await fetchBlob("/pages/7/file");
      assert(blob instanceof Blob, "快请求应正常返回 Blob");
      assertEqual(BLOB_TIMEOUT_MS, 60_000, "图片流默认超时应为 60 秒");
    }],
  ],
};

export default suite;
