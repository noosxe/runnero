import { Button } from "@/components/ui/button";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Spinner } from "@/components/ui/spinner";
import type { ImageUpdate } from "../../gen/api_pb";
import { usePullImage, useDismissImageUpdate } from "../../lib/api/query-hooks";
import { ArrowUpCircle, DownloadCloud, X } from "lucide-react";

export interface ImageUpdateNotificationProps {
  updates: ImageUpdate[];
  poolNameLookup?: Record<string, string>;
}

export function ImageUpdateNotification({
  updates,
  poolNameLookup = {},
}: ImageUpdateNotificationProps) {
  const pullMutation = usePullImage();
  const dismissMutation = useDismissImageUpdate();

  // A finished pull is no longer a notification (docs/03 §6).
  const pending = updates?.filter((up) => up.status !== "pulled") ?? [];
  if (pending.length === 0) return null;

  const handleDismiss = async (updateId: bigint) => {
    await dismissMutation.mutateAsync(updateId);
  };

  return (
    <div className="flex flex-col gap-3">
      {pending.map((up) => {
        const poolName = poolNameLookup[up.poolId.toString()] ?? `Pool #${up.poolId}`;
        const requested = pullMutation.variables === up.poolId;
        const isPulling = up.status === "pulling" || (requested && pullMutation.isPending);
        const failure =
          up.status === "failed"
            ? up.error
            : requested && !isPulling
              ? pullMutation.error?.message
              : undefined;

        return (
          <Alert key={up.id.toString()} className="border-warning/30 bg-warning/5">
            <ArrowUpCircle className="text-warning" />
            <AlertTitle className="flex items-center gap-2">
              <span className="text-xs font-bold uppercase tracking-wider">
                Runner Image Update Available
              </span>
              <span className="rounded-md bg-warning/20 px-2 py-0.5 font-mono text-[10px] font-semibold">
                {poolName}
              </span>
            </AlertTitle>
            <AlertDescription>
              <p className="font-mono text-xs">
                Current: <span className="font-semibold">{up.currentImage}</span> &rarr; Latest:{" "}
                <span className="font-semibold">{up.latestDigest}</span>
              </p>
              <p className="mt-0.5 text-[11px]">
                New containers in this pool will use the updated image without interrupting active
                runners.
              </p>
              {failure !== undefined && (
                <p
                  role="alert"
                  className="mt-1 text-[11px] font-medium break-words text-destructive"
                >
                  Pull failed: {failure}
                </p>
              )}
              <div className="mt-2 flex items-center justify-end gap-2">
                <Button
                  size="xs"
                  onClick={() => pullMutation.mutate(up.poolId)}
                  disabled={isPulling}
                >
                  {isPulling ? (
                    <Spinner data-icon="inline-start" />
                  ) : (
                    <DownloadCloud data-icon="inline-start" />
                  )}
                  <span>{isPulling ? "Pulling..." : "Pull Update"}</span>
                </Button>

                {!isPulling && (
                  <Tooltip>
                    <TooltipTrigger
                      render={
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          aria-label="Dismiss update notification"
                          onClick={() => handleDismiss(up.id)}
                        />
                      }
                    >
                      <X />
                    </TooltipTrigger>
                    <TooltipContent>Dismiss update notification</TooltipContent>
                  </Tooltip>
                )}
              </div>
            </AlertDescription>
          </Alert>
        );
      })}
    </div>
  );
}
