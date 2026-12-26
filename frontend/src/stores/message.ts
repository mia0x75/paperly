import { defineStore } from "pinia";
import { shallowRef, watch, type Ref } from "vue";
import { messageApi } from "../api/message";
import type { MessageSummary } from "../api/types";

// The bell and inbox load different pages. Share confirmed changes only.
const useMessageReads = defineStore("messageReads", () => {
  const latest = shallowRef<{ id: number | null; deleted?: boolean }>();

  async function markRead(id: number | null) {
    if (id === null) await messageApi.markAllRead();
    else await messageApi.markRead(id);
    latest.value = { id };
  }

  async function remove(id: number) {
    await messageApi.remove(id);
    latest.value = { id, deleted: true };
  }

  return { latest, markRead, remove };
});

export function useMessageReadSync(items: Ref<MessageSummary[]>, count?: Ref<number>) {
  const reads = useMessageReads();
  watch(() => reads.latest, change => {
    if (!change) return;
    if (change.deleted) {
      const index = items.value.findIndex(m => m.id === change.id);
      if (index >= 0) items.value.splice(index, 1);
      return;
    }
    for (const m of items.value) {
      if (change.id === null || m.id === change.id) m.is_read = true;
    }
    if (count) count.value = change.id === null ? 0 : Math.max(0, count.value - 1);
  }, { flush: "sync" });
  return reads;
}
