// Lightweight chart runtime helpers that stay in the eager entry: shared
// ResizeObserver/IntersectionObserver registries without uPlot.

interface ResizeEntry {
  cb: () => void;
  timer: number | null;
  el: Element;
}

const resizeEntries = new WeakMap<Element, ResizeEntry>();
const activeElements = new Set<Element>();
const pendingResize = new Set<ResizeEntry>();
let sharedObserver: ResizeObserver | null = null;
let resizeFrame: number | null = null;

function flushResize() {
  resizeFrame = null;
  const batch = Array.from(pendingResize);
  pendingResize.clear();
  for (const entry of batch) {
    if (entry.el.isConnected && resizeEntries.get(entry.el) === entry) entry.cb();
  }
}

function scheduleResize(entry: ResizeEntry) {
  pendingResize.add(entry);
  if (resizeFrame !== null) return;
  if (typeof requestAnimationFrame === "function") {
    resizeFrame = requestAnimationFrame(flushResize);
  } else {
    resizeFrame = setTimeout(flushResize, 0) as unknown as number;
  }
}

// observeResize shares one ResizeObserver and one 120ms debounce across all
// charts on a page. It returns an unsubscribe function that clears timers
// and detaches the element.
export function observeResize(el: Element, cb: () => void): () => void {
  if (typeof ResizeObserver === "undefined") return () => {};
  const entry: ResizeEntry = { cb, timer: null, el };
  resizeEntries.set(el, entry);
  activeElements.add(el);
  if (!sharedObserver) {
    sharedObserver = new ResizeObserver((entries) => {
      for (const e of entries) {
        const state = resizeEntries.get(e.target);
        if (!state) continue;
        if (!e.target.isConnected) {
          if (state.timer !== null) clearTimeout(state.timer);
          resizeEntries.delete(e.target);
          activeElements.delete(e.target);
          pendingResize.delete(state);
          sharedObserver?.unobserve(e.target);
          continue;
        }
        if (state.timer !== null) clearTimeout(state.timer);
        state.timer = setTimeout(() => {
          state.timer = null;
          if (e.target.isConnected) scheduleResize(state);
        }, 120) as unknown as number;
      }
    });
  }
  sharedObserver.observe(el);
  return () => {
    const state = resizeEntries.get(el);
    if (state?.timer !== null && state?.timer !== undefined) clearTimeout(state.timer);
    resizeEntries.delete(el);
    activeElements.delete(el);
    if (state) pendingResize.delete(state);
    sharedObserver?.unobserve(el);
    if (!activeElements.size && sharedObserver) {
      sharedObserver.disconnect();
      sharedObserver = null;
    }
  };
}

interface VisibilityEntry {
  el: Element;
  cb: () => void;
}

const visibilityEntries = new WeakMap<Element, VisibilityEntry>();
const activeVisibility = new Set<VisibilityEntry>();
let sharedVisibilityObserver: IntersectionObserver | null = null;

// observeVisible shares one IntersectionObserver across all mini graphs. It
// keeps the original 300px rootMargin and only fires once per element.
export function observeVisible(el: Element, cb: () => void): () => void {
  if (typeof IntersectionObserver === "undefined") {
    cb();
    return () => {};
  }
  const entry: VisibilityEntry = { el, cb };
  visibilityEntries.set(el, entry);
  activeVisibility.add(entry);
  if (!sharedVisibilityObserver) {
    sharedVisibilityObserver = new IntersectionObserver(
      (entries) => {
        for (const e of entries) {
          if (!e.isIntersecting) continue;
          const state = visibilityEntries.get(e.target);
          if (!state) continue;
          visibilityEntries.delete(e.target);
          activeVisibility.delete(state);
          sharedVisibilityObserver?.unobserve(e.target);
          if (!activeVisibility.size && sharedVisibilityObserver) {
            sharedVisibilityObserver.disconnect();
            sharedVisibilityObserver = null;
          }
          state.cb();
        }
      },
      { rootMargin: "300px 0px" },
    );
  }
  sharedVisibilityObserver.observe(el);
  return () => {
    const state = visibilityEntries.get(el);
    if (!state) return;
    visibilityEntries.delete(el);
    activeVisibility.delete(state);
    sharedVisibilityObserver?.unobserve(el);
    if (!activeVisibility.size && sharedVisibilityObserver) {
      sharedVisibilityObserver.disconnect();
      sharedVisibilityObserver = null;
    }
  };
}
