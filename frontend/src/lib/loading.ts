import { ref } from "vue";

const MIN_VISIBLE_MS = 400;

/** Keep manual refresh feedback visible without delaying the data or initial load. */
export function useRefresh(load: () => Promise<void>) {
  const refreshing = ref(false);
  async function refresh(): Promise<void> {
    refreshing.value = true;
    const visible = new Promise(resolve => setTimeout(resolve, MIN_VISIBLE_MS));
    try {
      await load();
    } finally {
      await visible;
      refreshing.value = false;
    }
  }
  return { refreshing, refresh };
}
