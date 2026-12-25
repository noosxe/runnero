import { AlertTriangle, CheckCircle2, DownloadCloud, XCircle } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { IMAGE_STATE_UNKNOWN } from "../../lib/api/query-hooks";
import { ImageStateUnknown } from "./image-state-unknown";
import type { CheckImageUpdateResponse, ImageUpdate } from "../../gen/api_pb";

export interface PoolImageStatusProps {
  /** The image the pool runs now, defaults applied. */
  image: string;
  /** The server's state for this pool, if it has any. */
  update?: ImageUpdate;
  /** Answer of the last manual check made in this view. */
  check?: CheckImageUpdateResponse;
  /** The PullImage call itself has not returned yet. */
  requestPending: boolean;
  /** The PullImage call itself failed. */
  requestError?: Error | null;
  onPull: () => void;
  onRefresh: () => void;
}

/**
 * Update and pull feedback of the "Runner Container Image" card (docs/03 §6).
 * The server's state wins over what this view has asked for, so a reload or a
 * second tab shows the same thing.
 */
export function PoolImageStatus({
  image,
  update,
  check,
  requestPending,
  requestError,
  onPull,
  onRefresh,
}: PoolImageStatusProps) {
  const pulling = requestPending || update?.status === "pulling";
  // A result for an image the pool no longer names says nothing about it.
  const current = update?.currentImage === image ? update : undefined;

  if (update?.status === IMAGE_STATE_UNKNOWN) {
    return (
      <div className="mt-3">
        <ImageStateUnknown onRefresh={onRefresh} />
      </div>
    );
  }

  if (pulling) {
    return (
      <div className="mt-3 flex flex-wrap items-center justify-between gap-2 text-xs">
        <span role="status" className="font-medium text-muted-foreground">
          Pulling the latest image
        </span>
        <Button size="xs" disabled>
          <Spinner data-icon="inline-start" />
          <span>Pulling...</span>
        </Button>
      </div>
    );
  }

  const failure = current?.status === "failed" ? current.error : undefined;
  const pulled = current?.status === "pulled";
  const available = current
    ? current.status === "available" || current.status === "failed"
    : check?.updateAvailable === true;
  const digest = current?.latestDigest || check?.update?.latestDigest;
  const errorText = failure ?? (pulled ? undefined : requestError?.message);
  const upToDate = !current && check?.updateAvailable === false;

  if (!available && !pulled && !upToDate && errorText === undefined) return null;

  return (
    <div className="mt-3 flex flex-col gap-2 text-xs">
      {errorText !== undefined && (
        <div role="alert" className="flex items-start gap-1.5 font-medium text-destructive">
          <XCircle className="mt-px size-3.5 shrink-0" />
          <span className="min-w-0 break-words">Pull failed: {errorText}</span>
        </div>
      )}
      {available && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-1.5 font-medium text-warning">
            <AlertTriangle className="size-3.5 shrink-0" />
            <span>
              Update available:{" "}
              <code className="font-mono text-[11px]">
                {digest ? `${digest.slice(0, 19)}...` : "Newer version in registry"}
              </code>
            </span>
          </div>
          <Button
            size="xs"
            onClick={onPull}
            className="bg-warning text-warning-foreground hover:bg-warning/80"
          >
            <DownloadCloud data-icon="inline-start" />
            <span>Pull Update</span>
          </Button>
        </div>
      )}
      {(pulled || upToDate) && (
        <div role="status" className="flex items-center gap-1.5 font-medium text-success">
          <CheckCircle2 className="size-3.5 shrink-0" />
          <span>
            {pulled ? "Image pulled and up-to-date" : "Image is up-to-date with registry"}
          </span>
        </div>
      )}
    </div>
  );
}
