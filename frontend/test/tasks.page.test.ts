import { assert, assertEqual, assertIncludes, type TestSuite } from "./assert";
import { flush, mountPage } from "./mount";
import TasksPage from "../src/pages/settings/TasksPage.vue";

export const taskCases: TestSuite["cases"] = [
  ["任务操作按服务端资格展示，耗尽的重排可显式恢复", async () => {
    const items = [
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
    assert(buttons.some(b => b.textContent.includes("清理完成") && b.disabled), "失败任务不可清理");
    buttons.find(b => b.textContent.includes("恢复一次"))?.click();
    await flush();
    assert(r.calls.some(c => c.method === "POST" && c.url.endsWith("/tasks/2/recover")), "恢复使用独立操作");
  }],
];
