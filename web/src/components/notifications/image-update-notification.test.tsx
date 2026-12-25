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
let mockPullState: { variables?: bigint; isPending: boolean; error: Error | null } = {
  isPending: false,
  error: null,
};

vi.mock("../../lib/api/query-hooks", () => ({
  usePullImage: () => ({
    mutate: mockPullMutate,
    ...mockPullState,
  }),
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

  it("drops a finished pull", () => {
    const { container } = render(<ImageUpdateNotification updates={withStatus("pulled")} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("shows why a pull failed and offers a retry", () => {
    render(<ImageUpdateNotification updates={withStatus("failed", "manifest unknown")} />);

    expect(screen.getByText("Pull failed: manifest unknown")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /pull update/i })).toBeEnabled();
  });

  it("shows an error of the pull request itself", () => {
    mockPullState = { variables: 1n, isPending: false, error: new Error("unreachable") };
    render(<ImageUpdateNotification updates={mockUpdates} />);
    mockPullState = { isPending: false, error: null };

    expect(screen.getByText("Pull failed: unreachable")).toBeInTheDocument();
  });
});
