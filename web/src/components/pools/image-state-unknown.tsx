import { HelpCircle, RefreshCw } from "lucide-react";
import { Button } from "@/components/ui/button";

/** Shown for a pull the page can no longer follow (docs/03 §6). */
export function ImageStateUnknown({ onRefresh }: { onRefresh: () => void }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
      <span role="status" className="flex items-start gap-1.5 font-medium text-muted-foreground">
        <HelpCircle className="mt-px size-3.5 shrink-0" />
        <span>Pull state unknown: the supervisor can't be reached</span>
      </span>
      <Button variant="outline" size="xs" onClick={onRefresh}>
        <RefreshCw data-icon="inline-start" />
        <span>Refresh</span>
      </Button>
    </div>
  );
}
