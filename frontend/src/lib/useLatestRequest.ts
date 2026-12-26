import { onBeforeUnmount } from "vue";

/** Each component owns its sequence, including retries and repeated selections. */
export function useLatestRequest(): () => () => boolean {
  let generation = 0;
  onBeforeUnmount(() => { generation++; });
  return () => {
    const request = ++generation;
    return () => request === generation;
  };
}
