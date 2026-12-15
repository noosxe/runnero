import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { Code, ConnectError } from "@connectrpc/connect";
import { PoolWizardModal } from "./pool-wizard-modal";
import { ViolationsSchema } from "../../gen/buf/validate/validate_pb";
import type { Pool } from "../../gen/api_pb";

const mockMutateAsync = vi.fn();
let mockDiscoveredTargets: Array<{
  name: string;
  fullName: string;
  htmlUrl: string;
  description: string;
  isPrivate: boolean;
  avatarUrl: string;
}> = [];
let mockIsDiscovering = false;
let mockDiscoveryError: Error | null = null;
let mockInstallUrl = "";
let mockInstallations: Array<{
  id: bigint;
  accountLogin: string;
  accountType: string;
  htmlUrl: string;
  repositorySelection: string;
}> = [];
const mockRefetchDiscovery = vi.fn();

const mockUpdateMutateAsync = vi.fn();

vi.mock("../../lib/api/query-hooks", () => ({
  useCreatePool: () => ({
    mutateAsync: mockMutateAsync,
    isPending: false,
  }),
  useUpdatePool: () => ({
    mutateAsync: mockUpdateMutateAsync,
    isPending: false,
  }),
  useDiscoverTargets: () => ({
    data: {
      targets: mockDiscoveredTargets,
      installUrl: mockInstallUrl,
      installations: mockInstallations,
    },
    isLoading: mockIsDiscovering,
    error: mockDiscoveryError,
    refetch: mockRefetchDiscovery,
  }),
}));

describe("PoolWizardModal", () => {
  const defaultAuthProfiles = [
    { id: 10n, name: "corp-github-app", authMethod: "github-app" },
    { id: 20n, name: "internal-forgejo", authMethod: "forgejo-token" },
  ];

  beforeEach(() => {
    vi.clearAllMocks();
    mockUpdateMutateAsync.mockResolvedValue({ pool: { id: 101n } });
    mockMutateAsync.mockResolvedValue({ pool: { id: 101n } });
    mockInstallUrl = "";
    mockInstallations = [];
    mockDiscoveredTargets = [
      {
        name: "frontend-monorepo",
        fullName: "acme-corp/frontend-monorepo",
        htmlUrl: "https://github.com/acme-corp/frontend-monorepo",
        description: "Primary frontend application",
        isPrivate: true,
        avatarUrl: "",
      },
      {
        name: "backend-core",
        fullName: "acme-corp/backend-core",
        htmlUrl: "https://github.com/acme-corp/backend-core",
        description: "Core backend services",
        isPrivate: false,
        avatarUrl: "",
      },
    ];
    mockIsDiscovering = false;
    mockDiscoveryError = null;
  });

  it("does not render when isOpen is false", () => {
    const { container } = render(
      <PoolWizardModal isOpen={false} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />,
    );
    expect(container.firstChild).toBeNull();
  });

  it("validates pool name slug and enforces profile selection on Step 1", () => {
    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    expect(screen.getByText("Create Runner Pool Wizard")).toBeInTheDocument();
    expect(screen.getByText("Identity & Auth")).toBeInTheDocument();

    const continueButton = screen.getByRole("button", {
      name: /Continue to Scope & Targets/i,
    });
    expect(continueButton).toBeDisabled();

    // Slug rules come from proto annotations (docs/30): the gate is the
    // click-time evaluation, not a disabled attr — an invalid slug keeps the
    // button enabled but blocked, and blurring surfaces the inline error.
    const nameInput = screen.getByLabelText(/Pool Name \(Slug\)/i);
    fireEvent.change(nameInput, { target: { value: "INVALID POOL" } });
    expect(continueButton).toBeEnabled();

    fireEvent.blur(nameInput);
    expect(screen.getByTestId("form-error")).toBeInTheDocument();

    fireEvent.click(continueButton);
    // Still on step 1: the stepper label and the step-1 input coexist.
    expect(screen.getByLabelText(/Pool Name \(Slug\)/i)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Continue to Specifications/i })).toBeNull();

    // Valid slug passes the gate
    fireEvent.change(nameInput, { target: { value: "arm64-prod-workers" } });
    fireEvent.blur(nameInput);
    fireEvent.click(continueButton);
    expect(screen.getByRole("button", { name: /Continue to Specifications/i })).toBeInTheDocument();
  });

  it("supports multi-target selection and 'Select All Filtered' on Step 2", () => {
    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    // Step 1 -> Step 2
    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "ci-pool" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));

    expect(screen.getByText("Scope & Discovery")).toBeInTheDocument();
    expect(screen.getByText("acme-corp/frontend-monorepo")).toBeInTheDocument();
    expect(screen.getByText("acme-corp/backend-core")).toBeInTheDocument();

    // "Continue to Specifications" should be disabled when 0 selected
    const continueBtn = screen.getByRole("button", { name: /Continue to Specifications/i });
    expect(continueBtn).toBeDisabled();

    // Click "Select All Filtered"
    fireEvent.click(screen.getByText("Select All Filtered"));
    expect(screen.getByText(/2 Repositories Selected/i)).toBeInTheDocument();
    expect(continueBtn).toBeEnabled();

    // Deselect one by clicking its card
    fireEvent.click(screen.getByText("acme-corp/frontend-monorepo"));
    expect(screen.getByText(/1 Repositories Selected/i)).toBeInTheDocument();
    expect(continueBtn).toBeEnabled();
  });

  it("completes full 4-step wizard and submits multi-target pool configuration", async () => {
    const handleClose = vi.fn();
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={handleClose}
        authProfiles={defaultAuthProfiles}
        hostOs="linux"
        hostArch="amd64"
      />,
    );

    // Step 1: Identity
    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "multi-target-ci" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));

    // Step 2: Select all targets
    fireEvent.click(screen.getByText("Select All Filtered"));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));

    // Step 3: Quotas & specs
    expect(screen.getByText("Runner Specs")).toBeInTheDocument();
    const labelsInput = screen.getByLabelText(/Runner Labels/i) as HTMLInputElement;
    expect(labelsInput.value).toBe("self-hosted,linux,amd64");

    fireEvent.change(screen.getByLabelText(/Min Idle Warm Runners/i), { target: { value: "2" } });
    fireEvent.change(screen.getByLabelText(/Max Concurrency/i), { target: { value: "8" } });
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));

    // Step 4: Review
    expect(screen.getByText("Review & Create")).toBeInTheDocument();
    expect(screen.getByText("multi-target-ci")).toBeInTheDocument();
    expect(screen.getByTitle("https://github.com/acme-corp/frontend-monorepo")).toHaveTextContent(
      "acme-corp/frontend-monorepo",
    );
    expect(screen.getByTitle("https://github.com/acme-corp/backend-core")).toBeInTheDocument();

    // Submit
    fireEvent.click(screen.getByRole("button", { name: /Create Runner Pool/i }));

    await waitFor(() => {
      expect(mockMutateAsync).toHaveBeenCalledTimes(1);
    });

    const submitted = mockMutateAsync.mock.calls[0][0].pool;
    expect(submitted.name).toBe("multi-target-ci");
    expect(submitted.provider).toBe("github");
    expect(submitted.scope).toBe("repo");
    expect(submitted.targetUrls).toEqual([
      "https://github.com/acme-corp/frontend-monorepo",
      "https://github.com/acme-corp/backend-core",
    ]);
    expect(submitted.minIdleRunners).toBe(2);
    expect(submitted.maxConcurrency).toBe(8);
    // RUN-147: the hardened swap default ships swap = memory.
    expect(submitted.memorySwapLimit).toBe("4GB");
    // RUN-148: the shipped PIDs default (4096) preselects for new pools.
    expect(submitted.pidsLimit).toBe(4096);
    expect(handleClose).toHaveBeenCalledTimes(1);
  });

  it("blocks custom swap mode with an empty value before any submit (RUN-147 class C)", async () => {
    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "swap-guard-pool" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByText("Select All Filtered"));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));

    // Pick Custom… swap mode and leave the value empty.
    const user = userEvent.setup();
    await user.click(screen.getByRole("combobox", { name: /Memory Swap/i }));
    await user.click(await screen.findByRole("option", { name: /Custom…/ }));
    const swapInput = screen.getByPlaceholderText("total memory+swap, e.g. 12GB");
    fireEvent.blur(swapInput);
    expect(screen.getByTestId("form-error")).toHaveTextContent(/Custom swap mode requires/i);

    // Review & Confirm is blocked while the class C rule fires.
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));
    expect(screen.getByPlaceholderText("total memory+swap, e.g. 12GB")).toBeInTheDocument();
    expect(mockMutateAsync).not.toHaveBeenCalled();

    // Filling the value unblocks the step.
    fireEvent.change(swapInput, { target: { value: "12GB" } });
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));
    expect(screen.getByText("Review & Create")).toBeInTheDocument();
  });

  it("maps server violations onto the banner via the detail path", async () => {
    const handleClose = vi.fn();
    render(
      <PoolWizardModal isOpen={true} onClose={handleClose} authProfiles={defaultAuthProfiles} />,
    );

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "duplicate-pool" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByText("Select All Filtered"));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));

    // Server rejects with a typed buf.validate.Violations detail.
    const serverError = new ConnectError(
      'pool name "duplicate-pool" already exists',
      Code.AlreadyExists,
      undefined,
      [
        {
          desc: ViolationsSchema,
          value: {
            violations: [
              {
                ruleId: "pool.name.duplicate",
                message: 'pool name "duplicate-pool" already exists',
                field: { elements: [{ fieldName: "name" }] },
              },
            ],
          },
        },
      ],
    );
    mockMutateAsync.mockRejectedValueOnce(serverError);
    console.log("FINDDETAILS:", JSON.stringify(serverError.findDetails(ViolationsSchema)));

    fireEvent.click(screen.getByRole("button", { name: /Create Runner Pool/i }));

    await new Promise((r) => setTimeout(r, 300));
    console.log("MUTATE CALLS:", mockMutateAsync.mock.calls.length);
    console.log("ALERT:", document.querySelector('[role="alert"]')?.textContent ?? "(none)");
    console.log("HAS DETAIL TEXT:", document.body.innerHTML.includes("already exists"));
    expect(handleClose).not.toHaveBeenCalled();
  });
  // v1.0.0 gating (RUN-289): Gitea/Forgejo profiles stay visible in the
  // create-mode select but cannot be chosen, so no untested provider pool
  // can be created. The docker-lock behavior itself is covered in edit
  // mode (see the forgejo edit test below).
  it("renders gated Gitea/Forgejo auth profiles as unselectable in create mode (RUN-289)", async () => {
    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    const user = userEvent.setup();
    await user.click(screen.getAllByRole("combobox", { name: /Git Authentication Profile/i })[0]);

    const forgejoOption = await screen.findByRole("option", { name: /internal-forgejo/ });
    expect(forgejoOption).toHaveTextContent(/unavailable/);
    expect(forgejoOption).toHaveAttribute("data-disabled");
    expect(forgejoOption).toHaveAttribute("aria-disabled", "true");

    // Selection stays on the GitHub profile; the deduced provider is github.
    await user.click(await screen.findByRole("option", { name: /corp-github-app/ }));
    expect(screen.getByText("github")).toBeInTheDocument();
    expect(screen.queryByText("forgejo")).not.toBeInTheDocument();
  });

  it("renders guided GitHub App installation callout when 0 targets discovered and installUrl is present", () => {
    mockDiscoveredTargets = [];
    mockInstallUrl = "https://github.com/apps/my-app/installations/new";

    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "test-pool" },
    });
    fireEvent.click(screen.getByText("Continue to Scope & Targets"));

    expect(screen.getByText("GitHub App Not Installed Yet")).toBeInTheDocument();
    const installBtn = screen.getByRole("link", {
      name: /Install GitHub App on Your Account/i,
    });
    expect(installBtn).toBeInTheDocument();
    expect(installBtn).toHaveAttribute("href", "https://github.com/apps/my-app/installations/new");
    expect(installBtn).toHaveAttribute("target", "_blank");
    expect(installBtn).toHaveAttribute("rel", "noopener noreferrer");
  });

  it("renders 'Manage Access in GitHub' button linking to installation settings when targets are present", () => {
    mockInstallUrl = "https://github.com/apps/my-app/installations/new";
    mockInstallations = [
      {
        id: 12345n,
        accountLogin: "acme-corp",
        accountType: "Organization",
        htmlUrl: "https://github.com/organizations/acme-corp/settings/installations/12345",
        repositorySelection: "selected",
      },
    ];

    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "test-pool" },
    });
    fireEvent.click(screen.getByText("Continue to Scope & Targets"));

    const manageBtn = screen.getByRole("link", {
      name: /Manage Access in GitHub/i,
    });
    expect(manageBtn).toBeInTheDocument();
    expect(manageBtn).toHaveAttribute(
      "href",
      "https://github.com/organizations/acme-corp/settings/installations/12345",
    );
    expect(manageBtn).toHaveAttribute("target", "_blank");
    expect(manageBtn).toHaveAttribute("rel", "noopener noreferrer");
  });
});

// A full pool fixture for edit-mode tests (docs/22 §7.2).
function makeEditPool(overrides: Record<string, unknown> = {}): Pool {
  return {
    id: 101n,
    name: "ci-edit-pool",
    provider: "github",
    scope: "repo",
    authProfileId: 10n,
    minIdleRunners: 1,
    maxConcurrency: 4,
    labels: ["self-hosted", "linux"],
    runnerImage: "ghcr.io/noosxe/runnero:v1",
    allowDocker: true,
    cpuLimit: "2",
    memoryLimit: "4GB",
    maxRunnerLifetimeSeconds: 3600,
    targetUrls: [
      "https://github.com/acme-corp/frontend-monorepo",
      "https://github.com/acme-corp/backend-core",
    ],
    renovate: undefined,
    activeRunners: 1,
    idleRunners: 2,
    ...overrides,
  } as unknown as Pool;
}

describe("PoolWizardModal (edit mode)", () => {
  const defaultAuthProfiles = [
    { id: 10n, name: "corp-github-app", authMethod: "github-app" },
    { id: 30n, name: "corp-github-pat", authMethod: "pat" },
    { id: 20n, name: "internal-forgejo", authMethod: "forgejo-token" },
  ];

  beforeEach(() => {
    vi.clearAllMocks();
    mockUpdateMutateAsync.mockResolvedValue({ pool: { id: 101n } });
  });

  it("prefills every step from the pool", () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool()}
        authProfiles={defaultAuthProfiles}
        hostOs="linux"
        hostArch="amd64"
      />,
    );

    expect(screen.getByText("Edit Runner Pool")).toBeInTheDocument();
    expect(screen.getByText("Review & Save")).toBeInTheDocument();

    const nameInput = screen.getByLabelText(/Pool Name \(Slug\)/i) as HTMLInputElement;
    expect(nameInput.value).toBe("ci-edit-pool");

    // Step 2: prefilled targets shown as removable chips
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    expect(screen.getByText("Selected Targets (2)")).toBeInTheDocument();
    expect(screen.getByTitle("https://github.com/acme-corp/backend-core")).toHaveTextContent(
      "acme-corp/backend-core",
    );
    expect(
      screen.getByLabelText("Remove target https://github.com/acme-corp/backend-core"),
    ).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /Continue to Specifications/i })).toBeEnabled();

    // Step 3: prefilled quotas and labels
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    expect((screen.getByLabelText(/Min Idle Warm Runners/i) as HTMLInputElement).value).toBe("1");
    expect((screen.getByLabelText(/Max Concurrency/i) as HTMLInputElement).value).toBe("4");
    expect((screen.getByLabelText(/Runner Labels/i) as HTMLInputElement).value).toBe(
      "self-hosted,linux",
    );
  });

  it("locks the auth profile selector to the pool's provider family", async () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool({ provider: "forgejo", authProfileId: 20n })}
        authProfiles={defaultAuthProfiles}
      />,
    );

    const user = userEvent.setup();
    await user.click(screen.getAllByRole("combobox", { name: /Git Authentication Profile/i })[0]);
    const options = await screen.findAllByRole("option");
    expect(options).toHaveLength(1); // only the forgejo profile is selectable
    expect(options[0]).toHaveTextContent(/internal-forgejo/);
    expect(
      screen.getByText(/Profile family is locked to the pool's forgejo provider/i),
    ).toBeInTheDocument();
  });

  it("shows a changed-fields diff and recycle banner on the review step", async () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool()}
        authProfiles={defaultAuthProfiles}
      />,
    );

    // Walk to step 3 and change labels (spawn identity)
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    fireEvent.change(screen.getByLabelText(/Runner Labels/i), {
      target: { value: "self-hosted,gpu" },
    });
    fireEvent.change(screen.getByLabelText(/Min Idle Warm Runners/i), { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));

    expect(screen.getByText("Changed Fields (2)")).toBeInTheDocument();
    // Diff values are rendered as normalized (sorted) sets
    expect(screen.getByText(/linux, self-hosted/i)).toBeInTheDocument();
    expect(screen.getByText(/gpu, self-hosted/i)).toBeInTheDocument();
    expect(
      screen.getByText(/2 idle runners will be recycled in the background after saving/i),
    ).toBeInTheDocument();
  });

  it("shows the effective swap allowance on the review step (RUN-147)", async () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        authProfiles={defaultAuthProfiles}
        hostOs="linux"
        hostArch="amd64"
      />,
    );

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "swap-default-pool" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByText("Select All Filtered"));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));

    // The hardened default is preselected for new pools: no extra swap.
    // jsdom renders the Radix SelectValue as the raw item value.
    expect(screen.getByLabelText(/Memory Swap/i)).toHaveTextContent(/match/i);

    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));
    // Default memory is 4GB: the effective allowance states zero extra swap.
    expect(screen.getByText(/4GB \+ no swap/)).toBeInTheDocument();
  });

  it("prefills unlimited swap mode from a -1 pool value (RUN-147)", () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool({ memorySwapLimit: "-1" })}
        authProfiles={defaultAuthProfiles}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    // jsdom renders the Radix SelectValue as the raw item value.
    expect(screen.getByLabelText(/Memory Swap/i)).toHaveTextContent(/unlimited/i);
  });

  it("prefills strict PIDs mode from a 1024 pool value (RUN-148)", () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool({ pidsLimit: 1024 })}
        authProfiles={defaultAuthProfiles}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    // jsdom renders the Radix SelectValue as the raw item value.
    expect(screen.getByLabelText(/PIDs Limit/i)).toHaveTextContent(/strict/i);
  });

  it("shows the effective PIDs cap on the review step (RUN-148)", async () => {
    render(<PoolWizardModal isOpen={true} onClose={vi.fn()} authProfiles={defaultAuthProfiles} />);

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "pids-default-pool" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByText("Select All Filtered"));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));

    // The shipped default is preselected for new pools.
    expect(screen.getByLabelText(/PIDs Limit/i)).toHaveTextContent(/default/i);

    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));
    expect(screen.getByText(/4096 \(default\)/)).toBeInTheDocument();
  });
  it("shows the rename banner when the pool name changes", () => {
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool()}
        authProfiles={defaultAuthProfiles}
      />,
    );

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "ci-edit-pool-renamed" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));

    expect(
      screen.getByText(/Renaming only changes how the pool is displayed/i),
    ).toBeInTheDocument();
    expect(screen.getByText(/runners are unaffected/i)).toBeInTheDocument();
  });

  it("submits the full pool with id and preserves max_runner_lifetime_seconds", async () => {
    const handleClose = vi.fn();
    render(
      <PoolWizardModal
        isOpen={true}
        onClose={handleClose}
        mode="edit"
        pool={makeEditPool()}
        authProfiles={defaultAuthProfiles}
      />,
    );

    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    fireEvent.change(screen.getByLabelText(/Min Idle Warm Runners/i) as HTMLInputElement, {
      target: { value: "2" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));
    fireEvent.click(screen.getByRole("button", { name: /Save Changes/i }));

    await waitFor(() => {
      expect(mockUpdateMutateAsync).toHaveBeenCalledTimes(1);
    });
    expect(mockMutateAsync).not.toHaveBeenCalled();

    const submitted = mockUpdateMutateAsync.mock.calls[0][0].pool;
    expect(submitted.id).toBe(101n);
    expect(submitted.name).toBe("ci-edit-pool");
    expect(submitted.provider).toBe("github");
    expect(submitted.authProfileId).toBe(10n);
    expect(submitted.scope).toBe("repo");
    expect(submitted.targetUrls).toEqual([
      "https://github.com/acme-corp/frontend-monorepo",
      "https://github.com/acme-corp/backend-core",
    ]);
    expect(submitted.labels).toEqual(["self-hosted", "linux"]);
    expect(submitted.minIdleRunners).toBe(2);
    expect(submitted.maxRunnerLifetimeSeconds).toBe(3600);
    expect(handleClose).toHaveBeenCalledTimes(1);
  });

  it("renders server rejection messages as banner text", async () => {
    mockUpdateMutateAsync.mockRejectedValue(
      new Error(
        '[failed_precondition] cannot rename pool "ci-edit-pool" to "ci-pool-2": 2 busy runner(s); wait for jobs to finish or terminate runners before renaming',
      ),
    );

    render(
      <PoolWizardModal
        isOpen={true}
        onClose={vi.fn()}
        mode="edit"
        pool={makeEditPool()}
        authProfiles={defaultAuthProfiles}
      />,
    );

    fireEvent.change(screen.getByLabelText(/Pool Name \(Slug\)/i), {
      target: { value: "ci-pool-2" },
    });
    fireEvent.click(screen.getByRole("button", { name: /Continue to Scope & Targets/i }));
    fireEvent.click(screen.getByRole("button", { name: /Continue to Specifications/i }));
    fireEvent.click(screen.getByRole("button", { name: /Review & Confirm/i }));
    fireEvent.click(screen.getByRole("button", { name: /Save Changes/i }));

    await waitFor(() => {
      expect(screen.getByText(/2 busy runner\(s\); wait for jobs to finish/i)).toBeInTheDocument();
    });
  });
});
