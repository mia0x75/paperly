import { assert, assertEqual, assertIncludes, assertNotIncludes, type TestSuite } from "./assert";
import { setSelectAt } from "./controls";
import { settingsApi } from "../src/api/settings";
import type { TaskListResponse } from "../src/api/types";
import { flush, mountPage } from "./mount";
import TasksPage from "../src/pages/settings/TasksPage.vue";

function page(id: number, status: number, cursor = 0): TaskListResponse {
  return {
    items: [{ id, kind: 3, status, priority: 0, retry_count: 0, can_retry: false, can_recover: false, created_at: "" }],
    counts: {}, next_cursor: cursor, has_more: cursor > 0,
  };
}

export const taskCases: TestSuite["cases"] = [
  ["切换任务筛选后忽略旧分页、旧错误和旧请求的加载结束", async () => {
    const r = await mountPage(TasksPage, { path: "/tasks", responses: { "GET /api/tasks": page(30, 2, 30) } });
    const button = (label: string) => Array.from(r.doc.querySelectorAll("button")).find(b => b.textContent.includes(label));
    const original = settingsApi.tasks;
    const requests: { resolve: (p: TaskListResponse) => void; reject: (e: Error) => void }[] = [];
    settingsApi.tasks = () => new Promise((resolve, reject) => requests.push({ resolve, reject }));
    try {
      button("加载更多")?.click();
      await flush();
      setSelectAt(r.doc, 0, "3");
      await flush();
      setSelectAt(r.doc, 0, "0");
      await flush();
      requests[1]!.reject(new Error("旧筛选失败"));
      await flush();
      assertNotIncludes(r.text, "旧筛选失败", "过期错误不应上屏");
      assertNotIncludes(r.text, "#30", "切换筛选应清空旧列表");
      assert(button("刷新")?.disabled === true, "过期请求不能结束当前加载");
      requests[2]!.resolve(page(40, 0));
      await flush();
      requests[0]!.resolve(page(20, 2, 20));
      await flush();
      assertIncludes(r.text, "#40", "保留待执行任务");
      assertNotIncludes(r.text, "#20", "旧分页不能追加");
      assert(!button("加载更多"), "旧分页不能恢复游标");
      assert(button("刷新")?.disabled === false, "当前加载结束");
    } finally {
      settingsApi.tasks = original;
    }
  }],
  ["任务筛选先返回的新列表不被旧列表覆盖", async () => {
    const r = await mountPage(TasksPage, { path: "/tasks", responses: { "GET /api/tasks": page(30, 2) } });
    const original = settingsApi.tasks;
    let finish!: (p: TaskListResponse) => void;
    settingsApi.tasks = async params => params?.status === 3 ? new Promise(resolve => { finish = resolve; }) : page(40, 0);
    try {
      setSelectAt(r.doc, 0, "3");
      await flush();
      setSelectAt(r.doc, 0, "0");
      await flush();
      finish(page(20, 3));
      await flush();
      assertIncludes(r.text, "#40", "保留最新筛选结果");
    } finally {
      settingsApi.tasks = original;
    }
  }],
  ["任务操作按服务端资格展示，耗尽的重排可显式恢复", async () => {
    const items = [
      { id: 4, kind: 5, status: 3, can_retry: false, can_recover: false, retry_count: 4 },
      { id: 3, kind: 3, status: 3, can_retry: true, retry_count: 1 },
      { id: 2, kind: 5, status: 3, can_recover: true, retry_count: 3 },
      { id: 1, kind: 3, status: 3, can_retry: false, retry_count: 3 },
    ];
    const r = await mountPage(TasksPage, { path: "/tasks", responses: {
      "GET /api/tasks": { items, counts: { 3: 3 }, has_more: false, next_cursor: 0 },
      "POST /api/tasks/2/recover": {},
    } });
    const buttons = Array.from(r.doc.querySelectorAll("button"));
    assertEqual(buttons.filter(b => b.textContent.includes("重试")).length, 1, "只能重试未耗尽任务");
    assertIncludes(r.text, "重试次数已耗尽", "说明耗尽原因");
    assertIncludes(r.text, "请先排除故障，仅可恢复一次", "避免浪费最后一次恢复机会");
    assertIncludes(r.text, "人工核对", "恢复耗尽后说明后续处理");
    assertEqual(buttons.filter(b => b.textContent.includes("恢复一次")).length, 1, "仅提供一次恢复");
    assert(buttons.some(b => b.textContent.includes("清理完成") && b.disabled), "失败任务不可清理");
    buttons.find(b => b.textContent.includes("恢复一次"))?.click();
    await flush();
    assert(r.calls.some(c => c.method === "POST" && c.url.endsWith("/tasks/2/recover")), "恢复使用独立操作");
  }],
];
