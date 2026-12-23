import { lazy, Suspense } from "react";

// The stack's view (cards, motion) is its own chunk, fetched right after the
// first render, so motion stays out of the main bundle. toast() only writes
// to the store in toast.tsx, and the view shows whatever is queued once it
// arrives. A chunk that fails to load leaves the stack empty rather than
// replacing the page with the chunk error screen.
const BoardToaster = lazy(() =>
  import("@/components/base/toast/toaster").then(
    (m) => ({ default: m.Toaster }),
    () => ({ default: () => null }),
  ),
);

/**
 * The app's one toast stack: BoardUI's Toaster, lifted above the phone tab
 * bar. `toast` from stores/toast keeps working and draws here.
 */
export function Toaster() {
  return (
    <Suspense fallback={null}>
      <BoardToaster
        position="bottom-end"
        className="bottom-[calc(var(--tabbar-h)+0.75rem)] sm:bottom-[calc(var(--tabbar-h)+1.5rem)]"
      />
    </Suspense>
  );
}
