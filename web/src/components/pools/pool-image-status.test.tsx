import { describe, it, expect, vi } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { PoolImageStatus, type PoolImageStatusProps } from "./pool-image-status";
import type { CheckImageUpdateResponse, ImageUpdate } from "../../gen/api_pb";

const image = "example.com/runner:v1";

const update = (status: string, extra: Partial<ImageUpdate> = {}) =>
  ({
    id: 1n,
    poolId: 1n,
    currentImage: image,
    latestDigest: "sha256:0123456789abcdef0123456789abcdef",
    status,
    error: "",
    ...extra,
  }) as ImageUpdate;

const checked = (updateAvailable: boolean) => ({ updateAvailable }) as CheckImageUpdateResponse;

function renderStatus(props: Partial<PoolImageStatusProps> = {}) {
  const onPull = vi.fn();
  const onRefresh = vi.fn();
  const view = render(
    <PoolImageStatus
      image={image}
      requestPending={false}
      onPull={onPull}
      onRefresh={onRefresh}
      {...props}
    />,
  );
  return { ...view, onPull, onRefresh };
}

const pullButton = () => screen.queryByRole("button", { name: /pull update/i });

describe("PoolImageStatus", () => {
  it("shows nothing before any check or pull", () => {
    const { container } = renderStatus();
    expect(container).toBeEmptyDOMElement();
  });

  it("offers the pull for an available update", () => {
    const { onPull } = renderStatus({ update: update("available") });
    expect(screen.getByText(/update available/i)).toBeInTheDocument();
    fireEvent.click(pullButton()!);
    expect(onPull).toHaveBeenCalled();
  });

  it.each([
    ["the server reports a pull", { update: update("pulling"), check: checked(true) }],
    ["the request has not returned", { update: update("available"), requestPending: true }],
  ])("shows Pulling and blocks a second press while %s", (_, props) => {
    renderStatus(props);
    expect(screen.getByRole("button", { name: /pulling/i })).toBeDisabled();
    expect(pullButton()).toBeNull();
    expect(screen.queryByText(/update available/i)).toBeNull();
  });

  it("claims no pull it cannot follow, and offers a refresh", () => {
    const { onRefresh } = renderStatus({ update: update("unknown"), check: checked(true) });
    expect(screen.getByText(/pull state unknown/i)).toBeInTheDocument();
    expect(screen.queryByText(/pulling/i)).toBeNull();
    expect(pullButton()).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    expect(onRefresh).toHaveBeenCalled();
  });

  it("reports success over an earlier check that found an update", () => {
    renderStatus({ update: update("pulled"), check: checked(true) });
    expect(screen.getByText("Image pulled and up-to-date")).toBeInTheDocument();
    expect(screen.queryByText(/update available/i)).toBeNull();
    expect(pullButton()).toBeNull();
  });

  it("shows why the pull failed and allows a retry", () => {
    const { onPull } = renderStatus({ update: update("failed", { error: "manifest unknown" }) });
    expect(screen.getByRole("alert")).toHaveTextContent("Pull failed: manifest unknown");
    fireEvent.click(pullButton()!);
    expect(onPull).toHaveBeenCalled();
  });

  it("shows an error of the pull request itself", () => {
    renderStatus({ check: checked(true), requestError: new Error("unreachable") });
    expect(screen.getByRole("alert")).toHaveTextContent("Pull failed: unreachable");
    expect(pullButton()).toBeEnabled();
  });

  it("reports an up-to-date check", () => {
    renderStatus({ check: checked(false) });
    expect(screen.getByText("Image is up-to-date with registry")).toBeInTheDocument();
  });

  it("ignores a result for an image the pool no longer uses", () => {
    const { container } = renderStatus({
      update: update("pulled", { currentImage: "example.com/runner:v0" }),
    });
    expect(container).toBeEmptyDOMElement();
  });
});
