import { useState } from "react";
import { describe, it, expect, vi } from "vitest";
import { render, screen, fireEvent, act } from "@testing-library/react";
import { ImageUpdateNotification } from "./image-update-notification";
import type { ImageUpdate } from "../../gen/api_pb";

const mockUpdates: ImageUpdate[] = [
  {
    id: 10n,
    poolId: 1n,
    currentImage: "ghcr.io/noosxe/runnero:v1.1.0",
    latestDigest: "ghcr.io/noosxe/runnero:v1.2.0",
    status: "available",
    checkedAt: "2026-09-04T00:00:00Z",
  } as ImageUpdate,
];

const mockPullMutate = vi.fn();
const mockDismissMutate = vi.fn();
// Pools whose pull request fails. The mock keeps its state per caller, as a
// real mutation does.
let failingPools: bigint[] = [];

const mockRefresh = vi.fn();

vi.mock("../../lib/api/query-hooks", () => ({
  IMAGE_STATE_UNKNOWN: "unknown",
  useRefreshImageUpdates: () => mockRefresh,
  usePullImage: () => {
    const [error, setError] = useState<Error | null>(null);
    return {
      mutate: (poolId: bigint) => {
        mockPullMutate(poolId);
        setError(failingPools.includes(poolId) ? new Error(`unreachable ${poolId}`) : null);
      },
      isPending: false,
      error,
    };
  },
  useDismissImageUpdate: () => ({
    mutateAsync: mockDismissMutate,
  }),
}));

const withStatus = (status: string, error = "") => [
  { ...mockUpdates[0], status, error } as ImageUpdate,
];

describe("ImageUpdateNotification", () => {
  it("renders nothing when updates array is empty", () => {
    const { container } = render(<ImageUpdateNotification updates={[]} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("renders update notification card and handles pull / dismiss clicks", async () => {
    render(
      <ImageUpdateNotification updates={mockUpdates} poolNameLookup={{ "1": "pool-linux-ci" }} />,
    );

    expect(screen.getByText("Runner Image Update Available")).toBeInTheDocument();
    expect(screen.getByText("pool-linux-ci")).toBeInTheDocument();
    expect(screen.getByText("ghcr.io/noosxe/runnero:v1.1.0")).toBeInTheDocument();
    expect(screen.getByText("ghcr.io/noosxe/runnero:v1.2.0")).toBeInTheDocument();

    const pullBtn = screen.getByRole("button", { name: /pull update/i });
    await act(async () => {
      fireEvent.click(pullBtn);
    });
    expect(mockPullMutate).toHaveBeenCalledWith(1n);

    const dismissBtn = screen.getByRole("button", { name: "Dismiss update notification" });
    await act(async () => {
      fireEvent.click(dismissBtn);
    });
    expect(mockDismissMutate).toHaveBeenCalledWith(10n);
  });

  it("follows the server while a pull runs, with no dismiss button", () => {
    render(<ImageUpdateNotification updates={withStatus("pulling")} />);

    expect(screen.getByRole("button", { name: /pulling/i })).toBeDisabled();
    expect(screen.queryByRole("button", { name: "Dismiss update notification" })).toBeNull();
  });

  it("claims no pull it cannot follow, and offers a refresh", () => {
    render(<ImageUpdateNotification updates={withStatus("unknown")} />);

    expect(screen.getByText(/pull state unknown/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /pull/i })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    expect(mockRefresh).toHaveBeenCalled();
  });

  it("drops a finished pull", () => {
    const { container } = render(<ImageUpdateNotification updates={withStatus("pulled")} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("shows why a pull failed and offers a retry", () => {
    render(<ImageUpdateNotification updates={withStatus("failed", "manifest unknown")} />);

    expect(screen.getByText("Pull failed: manifest unknown")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /pull update/i })).toBeEnabled();
  });

  it("keeps each row's request error when another pool is pressed", () => {
    failingPools = [1n, 2n];
    render(
      <ImageUpdateNotification
        updates={[mockUpdates[0], { ...mockUpdates[0], id: 11n, poolId: 2n } as ImageUpdate]}
      />,
    );

    const [first, second] = screen.getAllByRole("button", { name: /pull update/i });
    fireEvent.click(first);
    fireEvent.click(second);
    failingPools = [];

    expect(screen.getByText("Pull failed: unreachable 1")).toBeInTheDocument();
    expect(screen.getByText("Pull failed: unreachable 2")).toBeInTheDocument();
  });
});
