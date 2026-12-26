<template>
  <div class="flex flex-col gap-8">
    <!-- Empty state: with no kids at all, the home page shows no dashboard and
         guides the user straight to creating a profile. No redirect — a redirect
         would make "click home" jump to another page for no reason and look like
         a misclick. -->
    <ErrorState v-if="kidStore.error" :message="kidStore.error" retry-label="重试" @retry="kidStore.fetchList" />
    <EmptyState
      v-else-if="showEmpty"
      icon="person_add"
      title="还没有学生档案"
      description="先添加一个孩子，首页就会显示他的试卷归档与分析面板。"
      action-label="添加第一个孩子"
      @action="goCreateKid"
    />
    <EmptyState
      v-else-if="!kidStore.loading && selectedId === null"
      title="所有学生均已毕业"
      description="已归档的试卷仍可查看。"
      action-label="查看归档试卷"
      @action="router.push('/exams')"
    />

    <template v-else>
      <ErrorState v-if="error" :message="error" retry-label="重试" @retry="load" />

      <div
        v-else-if="dashboard"
        class="flex flex-col gap-8"
      >
        <DashboardPanels
          :data="dashboard"
          :kid-id="dashboard.kid.id"
          :trend-days="trendDays"
          :all-kids="allKids"
          @update:trend-days="onTrendDays"
        />

        <!-- ═══ ROW 5 · System monitoring (parent-only) ═══ -->
        <section
          data-testid="system-monitor"
          class="bg-card text-card-foreground flex flex-col gap-4 rounded-xl border py-4 shadow-sm"
        >
          <div class="flex items-center gap-2 px-4 text-base font-medium">
            <Icon name="settings" :size="20" />
            系统运行监控
          </div>
          <div class="px-4">
            <Table :columns="healthColumns" :data="healthRows">
              <!-- Status uses only a dot: green=ok / yellow=warning / red=error.
                   No text (compact); title + aria-label keep accessibility and
                   hover explanation. -->
              <template #cell-status="{ value }">
                <span
                  class="inline-block size-2 rounded-full"
                  :class="statusDotClass(String(value))"
                  :title="statusLabel(String(value))"
                  :aria-label="statusLabel(String(value))"
                  role="img"
                />
              </template>
            </Table>
          </div>
          <!-- Mobile: persistent accent chips; desktop: transparent until hover. -->
          <div class="px-4 text-xs text-muted-foreground flex items-center gap-4 justify-center">
            <LegendChip dot-class="bg-success">正常</LegendChip>
            <LegendChip dot-class="bg-warning">警告</LegendChip>
            <LegendChip dot-class="bg-destructive">错误</LegendChip>
          </div>
        </section>
      </div>

      <p v-else class="text-muted-foreground text-sm">加载中…</p>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRouter } from "vue-router";
import DashboardPanels from "../components/DashboardPanels.vue";
import LegendChip from "../components/LegendChip.vue";
import EmptyState from "../components/EmptyState.vue";
import ErrorState from "../components/ErrorState.vue";
import Icon from "../components/Icon.vue";
import Table, { type TableColumn } from "../components/Table.vue";
import { dashboardApi } from "../api/dashboard";
import { useLatestRequest } from "../lib/useLatestRequest";
import { metricsApi } from "../api/metrics";
import { useKidStore } from "../stores/kid";
import type { Dashboard, KidPersistence, MetricsSummary } from "../api/types";

/**
 * HomePage: the parent home page (`/`).
 *
 * ROW 1~4 via DashboardPanels; the first three KPI cards carry their own filter,
 * the rest follows the currently selected kid. ROW 5 system monitoring is
 * parent-only. The kid list comes from kidStore (no re-query here).
 */
const router = useRouter();
const kidStore = useKidStore();
// Wait for the list to validate the persisted selection before requesting a dashboard.
const selectedId = computed(() => kidStore.list.length ? kidStore.selectedId : null);

const trendDays = ref<7 | 30>(30);
const dashboard = ref<Dashboard | null>(null);
const error = ref("");
const metrics = ref<MetricsSummary | null>(null);
// Multi-kid persistence series; null = not loaded/unsupported (ROW2 falls back to single-kid).
const allKids = ref<KidPersistence[] | null>(null);

/**
 * Show the empty state only when loading finished with no kids: test list, not
 * selectedId — selectedId is also null mid-load and would flash the empty state.
 */
const showEmpty = computed(() => !kidStore.loading && kidStore.list.length === 0);

const healthColumns: TableColumn[] = [
  { key: "title", title: "检查项" },
  { key: "status", title: "状态", class: "w-20" },
  { key: "value", title: "值", class: "w-32" },
  { key: "detail", title: "说明" },
];

const healthRows = computed<Record<string, unknown>[]>(
  () => (metrics.value?.health as unknown as Record<string, unknown>[]) ?? [],
);

/**
 * Health status -> dot color. Unknown statuses get muted gray, never "ok" — a new
 * backend value must not silently show green.
 */
function statusDotClass(status: string): string {
  switch (status) {
    case "ok":
      return "bg-success";
    case "warn":
      return "bg-warning";
    case "error":
    case "fail":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/40";
  }
}

/** Dot label (hover title + aria-label), no visual space. */
function statusLabel(status: string): string {
  switch (status) {
    case "ok":
      return "正常";
    case "warn":
      return "警告";
    case "error":
    case "fail":
      return "错误";
    default:
      return status;
  }
}

function goCreateKid(): void {
  void router.push({ name: "kids" });
}

function onTrendDays(days: 7 | 30): void {
  trendDays.value = days;
}

const startRequest = useLatestRequest();
async function load(): Promise<void> {
  const current = startRequest();
  error.value = "";
  // No kid selected: the backend requires kid_id, so skip (would only 400).
  if (selectedId.value === null) {
    dashboard.value = null;
    allKids.value = null;
    return;
  }
  try {
    const result = await dashboardApi.byKid(selectedId.value, trendDays.value);
    if (!current()) return;
    dashboard.value = result;
    allKids.value = null;
  } catch (e) {
    if (!current()) return;
    error.value = e instanceof Error ? e.message : String(e);
    dashboard.value = null;
    return;
  }
  // An unavailable multi-kid series falls back to the current single-kid line.
  try {
    const items = await dashboardApi.persistence(trendDays.value);
    if (!current()) return;
    // Array.isArray guards the shape: an older backend may return something unrecognized;
    // never feed malformed values to the chart.
    allKids.value = Array.isArray(items) && items.length > 0 ? items : null;
  } catch {
    if (current()) allKids.value = null;
  }
}

async function loadMetrics(): Promise<void> {
  try {
    metrics.value = await metricsApi.summary();
  } catch {
    // A failed monitor fetch must not error the page (ROW 1~4 are the content);
    // deliberately no error.value.
    metrics.value = null;
  }
}

watch([selectedId, trendDays], () => void load(), { immediate: true });

onMounted(() => {
  if (!kidStore.loading && kidStore.list.length === 0) {
    void kidStore.fetchList();
  }
  void loadMetrics();
});
</script>
