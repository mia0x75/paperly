import { onMounted, onUnmounted, onUpdated, type ObjectDirective } from "vue";

/** Observe the fixed-size placeholder: the authenticated fetch must wait for visibility. */
export function usePageThumbnail(load: (id: number) => void): ObjectDirective<HTMLElement, number | null> {
  const waiting = new Map<Element, number>();
  const observer = typeof IntersectionObserver === "function"
    ? new IntersectionObserver((entries) => {
        for (const entry of entries) if (entry.isIntersecting) reveal(entry.target);
      })
    : null;

  function remove(el: Element): void {
    waiting.delete(el);
    observer?.unobserve(el);
  }

  function reveal(el: Element): void {
    const id = waiting.get(el);
    if (id === undefined) return;
    remove(el);
    load(id);
  }

  function checkVisible(): void {
    for (const el of waiting.keys()) {
      const rect = el.getBoundingClientRect();
      if (rect.bottom <= 0 || rect.top >= window.innerHeight || rect.right <= 0 || rect.left >= window.innerWidth) continue;
      const parent = el.parentElement;
      if (parent && parent.scrollHeight > parent.clientHeight) {
        const bounds = parent.getBoundingClientRect();
        if (rect.bottom <= bounds.top || rect.top >= bounds.bottom) continue;
      }
      reveal(el);
    }
  }

  if (!observer) {
    onMounted(checkVisible);
    onUpdated(checkVisible);
    window.addEventListener("scroll", checkVisible, true);
    window.addEventListener("resize", checkVisible);
  }
  onUnmounted(() => {
    observer?.disconnect();
    window.removeEventListener("scroll", checkVisible, true);
    window.removeEventListener("resize", checkVisible);
    waiting.clear();
  });

  return {
    mounted(el, { value }) {
      if (value === null || value <= 0) return;
      waiting.set(el, value);
      observer?.observe(el);
    },
    unmounted: remove,
  };
}
