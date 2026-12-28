import { useEffect, useState, type FormEvent } from "react";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Field,
  FieldContent,
  FieldDescription,
  FieldGroup,
  FieldLabel,
} from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { InputGroup, InputGroupAddon, InputGroupInput } from "@/components/ui/input-group";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { cn } from "cn";
import { useNavigate } from "@tanstack/react-router";
import { usePageTitle } from "../hooks/use-page-title";
import { create } from "@bufbuild/protobuf";
import { useStore } from "@tanstack/react-form";
import {
  PoolSchema,
  LoginRequestSchema,
  SetupAdminRequestSchema,
  CreatePoolRequestSchema,
} from "../gen/api_pb";
import {
  useAppForm,
  validateMessage,
  groupByField,
  violationsFromConnectError,
  applyFieldErrors,
} from "../lib/forms";
import { toWireAuthMethod } from "../lib/utils/auth-methods";
import { FEATURE_DISABLED_HINT, FEATURES, isProviderGated } from "../lib/feature-gates";
import { getSuggestedRunnerLabels } from "../lib/utils/labels";
import {
  useOnboardingStatus,
  useSession,
  useLogin,
  useSetupAdmin,
  useCreateAuthProfile,
  useSetAppSetting,
  useCreatePool,
  useCompleteOnboarding,
} from "../lib/api/query-hooks";
import { useTheme, type Theme } from "../hooks/use-theme";
import {
  ShieldCheck,
  KeyRound,
  Sliders,
  CheckCircle2,
  AlertCircle,
  Sun,
  Moon,
  Monitor,
  Eye,
  EyeOff,
  ArrowRight,
  ArrowLeft,
  Server,
  Rocket,
  Info,
  FolderGit2,
  ExternalLink,
} from "lucide-react";

/**
 * Admin credentials form (docs/30 §5.4): wire rules (min_len on
 * SetupAdminRequest/LoginRequest) evaluate via protovalidate on the exact
 * request each submit sends; the 12-char policy and the confirm match are
 * class C UI rules (docs/30 §5.1).
 */
interface AdminFormValues {
  username: string;
  password: string;
  confirmPassword: string;
}

const ADMIN_FIELDS = ["username", "password", "confirmPassword"] as const;

/**
 * Initial pool form: free-form inputs on the wire Pool message; selects,
 * checkboxes, and mode pickers stay client state (no wire representation).
 */
interface PoolFormValues {
  poolName: string;
  repositoryUrl: string;
  minIdleRunners: string;
  maxConcurrency: string;
  labels: string;
  runnerImage: string;
  cpuLimit: string;
  memoryLimit: string;
  swapCustom: string;
  pidsCustom: string;
  renovateCron: string;
  renovateImage: string;
}

const POOL_FIELDS = [
  "poolName",
  "repositoryUrl",
  "minIdleRunners",
  "maxConcurrency",
  "labels",
  "runnerImage",
  "cpuLimit",
  "memoryLimit",
  "swapCustom",
  "pidsCustom",
  "renovateCron",
  "renovateImage",
] as const;

/** proto field → form key for the inline mapping (docs/30 §5.4). */
const PROTO_FIELD_TO_FORM: Record<string, keyof PoolFormValues> = {
  name: "poolName",
  min_idle_runners: "minIdleRunners",
  max_concurrency: "maxConcurrency",
  labels: "labels",
  runner_image: "runnerImage",
  cpu_limit: "cpuLimit",
  memory_limit: "memoryLimit",
  memory_swap_limit: "swapCustom",
  pids_limit: "pidsCustom",
};

function toIntOrZero(raw: string): number {
  const n = Number.parseInt(raw, 10);
  return Number.isFinite(n) && n > 0 ? n : 0;
}

export function OnboardingPage() {
  usePageTitle("Onboarding");
  const { data: status } = useOnboardingStatus();
  const { data: session } = useSession();
  const { theme, setTheme } = useTheme();
  const navigate = useNavigate();

  // Active step state (1: Admin, 2: Provider, 3: Safeguards, 4: Pool, 5: Review)
  const defaultStep = status?.adminCreated
    ? !session
      ? 1
      : !status.authProfileExists
        ? 2
        : !status.poolExists
          ? 4
          : 5
    : 1;
  const [stepOverride, setStepOverride] = useState<number | null>(null);
  const currentStep = stepOverride ?? defaultStep;
  const setCurrentStep = setStepOverride;
  const [error, setError] = useState<string | null>(null);

  // Skip states for optional steps
  const [gitProfileSkipped, setGitProfileSkipped] = useState(false);
  const [poolSkipped, setPoolSkipped] = useState(false);

  // Step 1: Admin Credentials (docs/30 toolkit — no hand-rolled stack)
  const adminForm = useAppForm({
    defaultValues: {
      username: "admin",
      password: "",
      confirmPassword: "",
    } as AdminFormValues,
  });
  const adminValues = useStore(adminForm.store, (s) => s.values);
  useStore(adminForm.store, (s) => s.fieldMeta);

  // Step 2: Git Provider State
  const [profileName, setProfileName] = useState("github-primary");
  const [authMethod, setAuthMethod] = useState<
    "github_app" | "github_pat" | "gitea_pat" | "forgejo_pat"
  >("github_pat");
  const [appId, setAppId] = useState("");
  const [privateKeyPem, setPrivateKeyPem] = useState("");
  const [token, setToken] = useState("");
  const [showToken, setShowToken] = useState(false);
  const [createdAuthProfileId, setCreatedAuthProfileId] = useState<bigint | null>(null);
  const [githubAppInstallPrompt, setGithubAppInstallPrompt] = useState<{
    installUrl: string;
    profileName: string;
  } | null>(null);

  // Step 3: Global Safeguards State
  const [totalAllowedRunners, setTotalAllowedRunners] = useState(20);
  const [totalIdleWarmPool, setTotalIdleWarmPool] = useState(5);
  const [shutdownTimeoutSeconds, setShutdownTimeoutSeconds] = useState(300);
  const [jobRetentionDays, setJobRetentionDays] = useState(30);

  // Step 4: Initial Pool State (docs/30 toolkit — no hand-rolled stack)
  const poolForm = useAppForm({
    defaultValues: {
      poolName: "default-pool",
      repositoryUrl: "https://github.com/my-org/my-repo",
      minIdleRunners: "1",
      maxConcurrency: "5",
      labels: getSuggestedRunnerLabels(undefined, undefined),
      runnerImage: "ghcr.io/noosxe/runnero:latest",
      cpuLimit: "2.0",
      memoryLimit: "4GB",
      swapCustom: "",
      pidsCustom: "",
      renovateCron: "0 2 * * *",
      renovateImage: "renovate/renovate:latest",
    } as PoolFormValues,
  });
  const poolValues = useStore(poolForm.store, (s) => s.values);
  useStore(poolForm.store, (s) => s.fieldMeta);
  const [scope, setScope] = useState<"repo" | "org">("repo");
  const suggestedLabels = getSuggestedRunnerLabels(
    status?.hostOs || session?.hostOs,
    status?.hostArch || session?.hostArch,
  );
  // Suggested labels prefill the form until the user edits the field
  // (the host architecture arrives with the async status).
  const [labelsTouched, setLabelsTouched] = useState(false);
  useEffect(() => {
    if (!labelsTouched) {
      poolForm.setFieldValue("labels", suggestedLabels);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- poolForm API is stable
  }, [suggestedLabels, labelsTouched]);

  // Memory swap mode (RUN-147): "match" hardens to swap = memory (no extra
  // swap — the shipped default); "default2x" keeps the Docker daemon default.
  const [swapMode, setSwapMode] = useState<"match" | "default2x" | "unlimited" | "custom">("match");
  const memorySwapLimit = (() => {
    switch (swapMode) {
      case "match":
        return poolValues.memoryLimit.trim() || "4GB";
      case "unlimited":
        return "-1";
      case "custom":
        return poolValues.swapCustom.trim();
      case "default2x":
        return "";
    }
  })();

  // PIDs cap (RUN-148): the shipped default (4096) preselects; 0 = unlimited.
  const [pidsMode, setPidsMode] = useState<"default" | "strict" | "unlimited" | "custom">(
    "default",
  );
  const pidsLimit = (() => {
    switch (pidsMode) {
      case "default":
        return 4096;
      case "strict":
        return 1024;
      case "unlimited":
        return 0;
      case "custom": {
        return toIntOrZero(poolValues.pidsCustom);
      }
    }
  })();
  const [allowDocker, setAllowDocker] = useState(true);
  const [renovateEnabled, setRenovateEnabled] = useState(false);

  // Deduced provider
  const deducedProvider =
    authMethod === "github_app" || authMethod === "github_pat"
      ? "github"
      : authMethod === "gitea_pat"
        ? "gitea"
        : "forgejo";

  // Enforce allowDocker for Gitea and Forgejo (docs/05 §4)
  const isDockerLocked = deducedProvider === "gitea" || deducedProvider === "forgejo";
  const effectiveAllowDocker = isDockerLocked ? true : allowDocker;

  // Derived skip and pool availability
  const isGitProfileSkipped =
    gitProfileSkipped || (!createdAuthProfileId && !status?.authProfileExists);
  const isPoolSkipped = poolSkipped || isGitProfileSkipped;
  const hasPoolToLaunch = !isPoolSkipped;

  // Mutations
  const setupAdminMutation = useSetupAdmin();
  const loginMutation = useLogin();
  const createAuthProfileMutation = useCreateAuthProfile();
  const setAppSettingMutation = useSetAppSetting();
  const createPoolMutation = useCreatePool();
  const completeOnboardingMutation = useCompleteOnboarding();

  // Skip to Dashboard shortcut
  const handleSkipToDashboard = async () => {
    setError(null);
    if (status?.adminCreated && !session) {
      setError("Please log in with administrator credentials first to complete setup.");
      setCurrentStep(1);
      return;
    }
    try {
      await completeOnboardingMutation.mutateAsync();
      navigate({ to: "/" });
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Failed to skip onboarding");
    }
  };

  const handleSkipProvider = () => {
    setError(null);
    setGitProfileSkipped(true);
    setCurrentStep(3);
  };

  const handleSkipSafeguards = () => {
    setError(null);
    setCurrentStep(4);
  };

  const handleSkipPool = () => {
    setError(null);
    setPoolSkipped(true);
    setCurrentStep(5);
  };

  /**
   * Shared admin evaluation (docs/30 §5.4): one protovalidate run on the
   * exact SetupAdminRequest/LoginRequest plus the class C confirm-match rule.
   * The 12-char policy rides wire-side on the `min_len` annotation (RUN-242),
   * so the protovalidate run carries it with the same message everywhere.
   */
  const runAdminEvaluation = (
    mode: "setup" | "login",
  ): Partial<Record<keyof AdminFormValues, string[]>> => {
    const fieldErrors: Partial<Record<keyof AdminFormValues, string[]>> = {};
    const { username, password, confirmPassword } = adminValues;

    const schema = mode === "setup" ? SetupAdminRequestSchema : LoginRequestSchema;
    const message = create(schema, { username, password });
    const { byField, messageLevel } = groupByField(validateMessage(schema, message));
    for (const [protoField, messages] of byField) {
      const key = protoField as keyof AdminFormValues;
      if (key === "username" || key === "password") {
        (fieldErrors[key] ??= []).push(...messages);
      }
    }
    for (const violation of messageLevel) {
      (fieldErrors.password ??= []).push(violation.message);
    }

    if (mode === "setup") {
      // Class C: the confirm-match check (the 12-char policy is wire-side).
      if (password !== confirmPassword) {
        (fieldErrors.confirmPassword ??= []).push("Passwords do not match");
      }
    }

    applyFieldErrors(adminForm, fieldErrors, ADMIN_FIELDS);
    return fieldErrors;
  };

  // Step 1 Submission: Create Master Admin
  const handleAdminSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);

    const fieldErrors = runAdminEvaluation("setup");
    if (Object.keys(fieldErrors).length > 0) {
      return;
    }

    try {
      await setupAdminMutation.mutateAsync({
        username: adminValues.username,
        password: adminValues.password,
      });
      setCurrentStep(2);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Failed to create administrator");
    }
  };

  // Step 1 Submission: Log in when administrator is already configured
  const handleAdminLogin = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);

    const fieldErrors = runAdminEvaluation("login");
    if (Object.keys(fieldErrors).length > 0) {
      return;
    }

    try {
      await loginMutation.mutateAsync({
        username: adminValues.username,
        password: adminValues.password,
      });
      setCurrentStep(!status?.authProfileExists ? 2 : !status?.poolExists ? 4 : 5);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Invalid administrator credentials");
    }
  };

  // Step 2 Submission
  const handleProviderSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);

    if (!profileName.trim()) {
      setError("Profile name is required");
      return;
    }

    try {
      let res;
      if (authMethod === "github_app") {
        if (!appId || !privateKeyPem.trim()) {
          setError("GitHub App ID and Private Key PEM are required");
          return;
        }
        const encoder = new TextEncoder();
        res = await createAuthProfileMutation.mutateAsync({
          name: profileName.trim(),
          authMethod: toWireAuthMethod("github_app"),
          appId: BigInt(appId.trim()),
          privateKey: encoder.encode(privateKeyPem.trim()),
          token: "",
        });
      } else {
        if (!token.trim()) {
          setError("Personal Access Token is required");
          return;
        }
        res = await createAuthProfileMutation.mutateAsync({
          name: profileName.trim(),
          authMethod: toWireAuthMethod(authMethod),
          appId: 0n,
          privateKey: new Uint8Array(),
          token: token.trim(),
        });
      }
      if (res?.profile?.id) {
        setCreatedAuthProfileId(res.profile.id);
      }
      setGitProfileSkipped(false);
      if (
        authMethod === "github_app" &&
        res?.profile?.installUrl &&
        (res.profile.installationsCount ?? 0) === 0
      ) {
        setGithubAppInstallPrompt({
          installUrl: res.profile.installUrl,
          profileName: res.profile.name || profileName.trim(),
        });
      } else {
        setCurrentStep(3);
      }
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Failed to register Git auth profile");
    }
  };

  // Step 3 Submission
  const handleSafeguardsSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);

    // The range of the same field on the Settings page. The form is noValidate,
    // so the input's min and max alone would stop nothing.
    if (
      !Number.isInteger(shutdownTimeoutSeconds) ||
      shutdownTimeoutSeconds < 30 ||
      shutdownTimeoutSeconds > 3600
    ) {
      setError("Graceful Shutdown Timeout must be a whole number between 30 and 3600.");
      return;
    }

    try {
      await Promise.all([
        setAppSettingMutation.mutateAsync({
          key: "total_allowed_runners",
          value: String(totalAllowedRunners),
        }),
        setAppSettingMutation.mutateAsync({
          key: "total_idle_warm_pool",
          value: String(totalIdleWarmPool),
        }),
        setAppSettingMutation.mutateAsync({
          key: "shutdown_timeout_seconds",
          value: String(shutdownTimeoutSeconds),
        }),
        setAppSettingMutation.mutateAsync({
          key: "job_retention_days",
          value: String(jobRetentionDays),
        }),
      ]);
      setCurrentStep(4);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : "Failed to save global constraints");
    }
  };

  /**
   * Build the exact wire Pool the launch will send (docs/30 §5.4) — the same
   * message the preview evaluates and the submit transmits.
   */
  const buildPoolPayload = () =>
    create(PoolSchema, {
      name: poolValues.poolName.trim(),
      provider: deducedProvider,
      minIdleRunners: toIntOrZero(poolValues.minIdleRunners),
      maxConcurrency: toIntOrZero(poolValues.maxConcurrency),
      labels: (poolValues.labels.trim() || suggestedLabels)
        .split(",")
        .map((l) => l.trim())
        .filter(Boolean),
      runnerImage: poolValues.runnerImage.trim() || "ghcr.io/noosxe/runnero:latest",
      allowDocker: effectiveAllowDocker,
      renovate: renovateEnabled
        ? {
            enabled: true,
            cronSchedule: poolValues.renovateCron.trim() || "0 2 * * *",
            image: poolValues.renovateImage.trim() || "renovate/renovate:latest",
          }
        : undefined,
      authProfileId: createdAuthProfileId ?? 1n,
      scope,
      cpuLimit: poolValues.cpuLimit.trim() || "2.0",
      memoryLimit: poolValues.memoryLimit.trim() || "4GB",
      memorySwapLimit,
      pidsLimit,
      maxRunnerLifetimeSeconds: 7200,
      targetUrls: poolValues.repositoryUrl.trim() ? [poolValues.repositoryUrl.trim()] : [],
    });

  /**
   * Shared pool evaluation (docs/30 §5.4): class A from protovalidate on the
   * CreatePoolRequest; class C for repo URL presence, the min≤max pairing and
   * the RUN-147 custom-mode rules. One map feeds inline errors, the step-4
   * gate, and the launch gate.
   */
  const runPoolEvaluation = (): {
    fieldErrors: Partial<Record<keyof PoolFormValues, string[]>>;
    banner: string[];
  } => {
    const fieldErrors: Partial<Record<keyof PoolFormValues, string[]>> = {};
    const banner: string[] = [];

    // Class C (docs/30 §5.1): URL presence, min≤max pairing, custom modes.
    if (!poolValues.repositoryUrl.trim()) {
      (fieldErrors.repositoryUrl ??= []).push("Repository URL is required");
    }
    const minIdle = toIntOrZero(poolValues.minIdleRunners);
    const maxConcurrency = toIntOrZero(poolValues.maxConcurrency);
    if (minIdle > maxConcurrency) {
      (fieldErrors.minIdleRunners ??= []).push("Min idle runners cannot exceed max concurrency");
    }
    if (swapMode === "custom" && !poolValues.swapCustom.trim()) {
      (fieldErrors.swapCustom ??= []).push("Custom swap mode requires a memory string (e.g. 8GB).");
    }
    if (pidsMode === "custom" && !poolValues.pidsCustom.trim()) {
      (fieldErrors.pidsCustom ??= []).push(
        "Custom PIDs mode requires a process ceiling (e.g. 512).",
      );
    }

    const { byField, messageLevel } = groupByField(
      validateMessage(
        CreatePoolRequestSchema,
        create(CreatePoolRequestSchema, { pool: buildPoolPayload() }),
      ),
    );
    for (const [protoField, messages] of byField) {
      const formKey = PROTO_FIELD_TO_FORM[protoField];
      if (formKey) {
        (fieldErrors[formKey] ??= []).push(...messages);
        continue;
      }
      banner.push(...messages);
    }
    for (const violation of messageLevel) {
      banner.push(violation.message);
    }

    applyFieldErrors(poolForm, fieldErrors, POOL_FIELDS);
    setError(banner.length > 0 ? banner.join("; ") : null);
    return { fieldErrors, banner };
  };

  // Step 4 Submission (advances to review)
  const handlePoolSubmit = (e: FormEvent) => {
    e.preventDefault();
    setError(null);

    const { fieldErrors, banner } = runPoolEvaluation();
    if (Object.keys(fieldErrors).length > 0 || banner.length > 0) {
      if (banner.length > 0) setError(banner[0]);
      return;
    }

    setPoolSkipped(false);
    setCurrentStep(5);
  };

  // Step 5 Submission (creates pool if configured and completes onboarding)
  const handleLaunchSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);

    try {
      if (hasPoolToLaunch) {
        const { fieldErrors, banner } = runPoolEvaluation();
        if (Object.keys(fieldErrors).length > 0 || banner.length > 0) {
          setError(
            banner.length > 0 ? banner.join("; ") : (Object.values(fieldErrors)[0]?.[0] ?? null),
          );
          return;
        }
        await createPoolMutation.mutateAsync({ pool: buildPoolPayload() });
      }

      await completeOnboardingMutation.mutateAsync();
      navigate({ to: "/" });
    } catch (err: unknown) {
      // Server is the authority (docs/30 §5.4): typed violations re-enter the
      // inline mapping; anything unmapped keeps the banner fallback.
      const violations = violationsFromConnectError(err);
      if (violations && hasPoolToLaunch) {
        const { byField, messageLevel } = groupByField(violations);
        const serverFieldErrors: Partial<Record<keyof PoolFormValues, string[]>> = {};
        const banner: string[] = messageLevel.map((v) => v.message);
        for (const [protoField, messages] of byField) {
          const formKey = PROTO_FIELD_TO_FORM[protoField];
          if (formKey) {
            serverFieldErrors[formKey] = messages;
          } else {
            banner.push(...messages);
          }
        }
        applyFieldErrors(poolForm, serverFieldErrors, POOL_FIELDS);
        setError(
          banner.length > 0 || Object.keys(serverFieldErrors).length > 0
            ? [banner, ...Object.values(serverFieldErrors)].flat().join("; ")
            : "Failed to launch runner pool",
        );
        return;
      }
      setError(
        err instanceof Error
          ? err.message
          : hasPoolToLaunch
            ? "Failed to launch runner pool"
            : "Failed to complete onboarding",
      );
    }
  };

  const steps = [
    { num: 1, label: "Admin", icon: ShieldCheck },
    { num: 2, label: "Git Auth", icon: KeyRound },
    { num: 3, label: "Safeguards", icon: Sliders },
    { num: 4, label: "Initial Pool", icon: Server },
    { num: 5, label: "Review", icon: Rocket },
  ];

  return (
    <main className="relative flex min-h-screen flex-col items-center justify-center p-4 bg-muted/50 text-foreground transition-colors ">
      {/* Theme Switcher */}
      <div className="absolute top-4 right-4 flex items-center rounded-xl border border-border bg-card p-1 shadow-xs bg-muted">
        <ToggleGroup
          size="sm"
          value={[theme]}
          onValueChange={(value) => {
            if (value[0]) setTheme(value[0] as Theme);
          }}
        >
          <ToggleGroupItem value="light" aria-label="Light">
            <Sun />
          </ToggleGroupItem>
          <ToggleGroupItem value="dark" aria-label="Dark">
            <Moon />
          </ToggleGroupItem>
          <ToggleGroupItem value="system" aria-label="System">
            <Monitor />
          </ToggleGroupItem>
        </ToggleGroup>
      </div>

      {/* Main Wizard Container */}
      <Card className="w-full max-w-2xl gap-0 p-6 sm:p-8">
        {/* Header */}
        <div className="relative text-center">
          {(status?.adminCreated || currentStep > 1) && (
            <Button
              variant="link"
              size="sm"
              onClick={handleSkipToDashboard}
              disabled={completeOnboardingMutation.isPending}
              className="mb-3 sm:absolute sm:right-0 sm:top-0 sm:mb-0"
            >
              Skip to Dashboard
              <ArrowRight data-icon="inline-end" />
            </Button>
          )}
          <div className="mx-auto mb-3 flex size-12 items-center justify-center rounded-xl bg-primary text-primary-foreground shadow-sm">
            <ShieldCheck className="size-6" />
          </div>
          <h1 className="text-2xl font-bold tracking-tight text-foreground">System Onboarding</h1>
          <p className="mt-1 text-xs text-muted-foreground">
            Configure master administrator, connect Git provider, and set concurrency safeguards
          </p>
        </div>

        {/* Step Progress Bar */}
        <div className="mt-8 flex items-center justify-between border-b border-border/60 pb-6 ">
          {steps.map((step) => {
            const Icon = step.icon;
            const isDone = currentStep > step.num;
            const isCurrent = currentStep === step.num;

            return (
              <div key={step.num} className="flex flex-1 flex-col items-center">
                <div
                  className={cn(
                    "flex size-9 items-center justify-center rounded-xl text-xs font-semibold transition-all",
                    isDone
                      ? "bg-success text-success-foreground"
                      : isCurrent
                        ? "bg-primary text-primary-foreground shadow-sm"
                        : "bg-muted text-muted-foreground",
                  )}
                >
                  {isDone ? <CheckCircle2 className="size-4" /> : <Icon className="size-4" />}
                </div>
                <span
                  className={cn(
                    "mt-1.5 text-[11px] font-medium",
                    isCurrent
                      ? "font-bold text-link"
                      : isDone
                        ? "text-foreground"
                        : "text-muted-foreground",
                  )}
                >
                  {step.label}
                </span>
              </div>
            );
          })}
        </div>

        {/* Error Alert */}
        {error && (
          <div className="mt-6 flex items-center gap-2 rounded-xl bg-destructive/10 p-3 text-xs text-destructive ">
            <AlertCircle className="size-4 shrink-0" />
            <span>{error}</span>
          </div>
        )}

        {/* Step 1: Admin Setup / Authentication */}
        {currentStep === 1 &&
          (status?.adminCreated ? (
            session ? (
              <div className="mt-6 text-xs">
                <div>
                  <h2 className="text-sm font-bold text-foreground ">
                    Step 1 of 5: Master Administrator Configured
                  </h2>
                  <p className="mt-0.5 text-muted-foreground ">
                    Master administrator credentials are configured and authenticated.
                  </p>
                </div>

                <div className="flex items-center gap-3 rounded-xl border border-success/30 bg-success/10 p-4 ">
                  <CheckCircle2 className="size-5 shrink-0 text-success " />
                  <div>
                    <div className="font-semibold text-success ">
                      Active Administrator Session ({session.username})
                    </div>
                    <div className="text-[11px] text-success ">
                      Session token is active. You may proceed with configuring Git providers and
                      runner pools, or skip to the dashboard.
                    </div>
                  </div>
                </div>

                <div className="pt-2">
                  <Button
                    onClick={() =>
                      setCurrentStep(!status.authProfileExists ? 2 : !status.poolExists ? 4 : 5)
                    }
                    className="w-full"
                  >
                    Next: Git Provider
                    <ArrowRight data-icon="inline-end" />
                  </Button>
                </div>
              </div>
            ) : (
              <form onSubmit={handleAdminLogin} noValidate className="mt-6 text-xs">
                <FieldGroup>
                  <div>
                    <h2 className="text-sm font-bold text-foreground ">
                      Step 1 of 5: Master Administrator Authentication
                    </h2>
                    <p className="mt-0.5 text-muted-foreground ">
                      Administrator credentials are already configured. Please log in with your
                      master credentials to continue onboarding.
                    </p>
                  </div>

                  <adminForm.AppField name="username">
                    {(field) => (
                      <field.TextField
                        label="Admin Username"
                        id="admin-username"
                        autoComplete="username"
                        onBlurExtra={() => runAdminEvaluation("login")}
                      />
                    )}
                  </adminForm.AppField>

                  <adminForm.AppField name="password">
                    {(field) => (
                      <field.PasswordField
                        label="Admin Password"
                        id="admin-password"
                        autoComplete="current-password"
                        autoFocus
                        onBlurExtra={() => runAdminEvaluation("login")}
                      />
                    )}
                  </adminForm.AppField>

                  <div className="pt-2">
                    <Button
                      type="submit"
                      onMouseDown={(e) => e.preventDefault()}
                      disabled={loginMutation.isPending}
                      className="w-full"
                    >
                      {loginMutation.isPending ? "Authenticating..." : "Log In to Continue Setup"}
                      <ArrowRight data-icon="inline-end" />
                    </Button>
                  </div>
                </FieldGroup>
              </form>
            )
          ) : (
            <form onSubmit={handleAdminSubmit} noValidate className="mt-6 text-xs">
              <FieldGroup>
                <div>
                  <h2 className="text-sm font-bold text-foreground ">
                    Step 1 of 5: Create Master Administrator
                  </h2>
                  <p className="mt-0.5 text-muted-foreground ">
                    Administrative credentials are protected with bcrypt password hashing and 24h
                    JWT sessions.
                  </p>
                </div>

                <adminForm.AppField name="username">
                  {(field) => (
                    <field.TextField
                      label="Admin Username"
                      id="admin-username"
                      autoComplete="username"
                      autoFocus
                      onBlurExtra={() => runAdminEvaluation("setup")}
                    />
                  )}
                </adminForm.AppField>

                <adminForm.AppField name="password">
                  {(field) => (
                    <field.PasswordField
                      label="Password (min 12 characters)"
                      id="admin-password"
                      autoComplete="new-password"
                      onBlurExtra={() => runAdminEvaluation("setup")}
                    />
                  )}
                </adminForm.AppField>

                <adminForm.AppField name="confirmPassword">
                  {(field) => (
                    <field.PasswordField
                      label="Confirm Password"
                      id="admin-confirm-password"
                      autoComplete="new-password"
                      onBlurExtra={() => runAdminEvaluation("setup")}
                    />
                  )}
                </adminForm.AppField>

                <div className="pt-2">
                  <Button
                    type="submit"
                    onMouseDown={(e) => e.preventDefault()}
                    disabled={setupAdminMutation.isPending}
                    className="w-full"
                  >
                    {setupAdminMutation.isPending ? "Creating Admin..." : "Next: Git Provider"}
                    <ArrowRight data-icon="inline-end" />
                  </Button>
                </div>
              </FieldGroup>
            </form>
          ))}

        {/* Step 2: Git Provider Auth Profile */}
        {currentStep === 2 && githubAppInstallPrompt ? (
          <div className="mt-6 text-xs">
            <div>
              <h2 className="text-sm font-bold text-foreground ">
                Step 2 of 5: Install GitHub App on Your Account
              </h2>
              <p className="mt-0.5 text-muted-foreground ">
                Profile &ldquo;{githubAppInstallPrompt.profileName}&rdquo; was created successfully.
              </p>
            </div>

            <Card className="gap-0 border-primary/25 bg-primary/5 p-5">
              <div className="flex items-start gap-3">
                <div className="flex size-10 shrink-0 items-center justify-center rounded-xl bg-primary text-primary-foreground">
                  <FolderGit2 className="size-5" />
                </div>
                <div>
                  <h3 className="text-sm font-bold text-foreground">
                    Action Required: Install App in GitHub
                  </h3>
                  <p className="mt-1 text-xs text-muted-foreground">
                    Your GitHub App credentials have been saved and encrypted. To allow runnero to
                    access your repositories and register self-hosted runners, install the app on
                    your GitHub user account or organization.
                  </p>
                  <div className="mt-4 flex flex-wrap items-center gap-3">
                    <Button
                      render={
                        <a
                          href={githubAppInstallPrompt.installUrl}
                          target="_blank"
                          rel="noopener noreferrer"
                        />
                      }
                    >
                      <ExternalLink data-icon="inline-start" />
                      Install GitHub App on GitHub
                    </Button>
                  </div>
                </div>
              </div>
            </Card>

            <div className="flex gap-3 pt-2">
              <Button variant="outline" onClick={() => setGithubAppInstallPrompt(null)}>
                <ArrowLeft data-icon="inline-start" />
                Edit Credentials
              </Button>
              <Button
                className="flex-1"
                onClick={() => {
                  setGithubAppInstallPrompt(null);
                  setCurrentStep(3);
                }}
              >
                Continue: Safeguards
                <ArrowRight data-icon="inline-end" />
              </Button>
            </div>
          </div>
        ) : (
          currentStep === 2 && (
            <form onSubmit={handleProviderSubmit} noValidate className="mt-6 text-xs">
              <FieldGroup>
                <div>
                  <h2 className="text-sm font-bold text-foreground ">
                    Step 2 of 5: Connect Git Provider
                  </h2>
                  <p className="mt-0.5 text-muted-foreground ">
                    Register authentication credentials to fetch runner registration tokens and
                    orchestrate pools.
                  </p>
                </div>

                {/* Provider Type Selection */}
                <Field>
                  <FieldLabel>Provider Method</FieldLabel>
                  <div className="mt-2 grid grid-cols-2 gap-2 sm:grid-cols-4">
                    {[
                      { id: "github_pat", label: "GitHub PAT" },
                      { id: "github_app", label: "GitHub App" },
                      { id: "gitea_pat", label: "Gitea PAT" },
                      { id: "forgejo_pat", label: "Forgejo PAT" },
                    ].map((m) => (
                      <Button
                        key={m.id}
                        type="button"
                        variant="outline"
                        disabled={isProviderGated(m.id)}
                        title={
                          isProviderGated(m.id)
                            ? `${m.label} — ${FEATURE_DISABLED_HINT}`
                            : undefined
                        }
                        aria-pressed={authMethod === m.id}
                        onClick={() => setAuthMethod(m.id as any)}
                        className={cn(
                          "h-auto w-full py-2.5",
                          authMethod === m.id &&
                            "border-primary bg-primary/5 text-link font-semibold",
                        )}
                      >
                        {m.label}
                      </Button>
                    ))}
                  </div>
                </Field>

                <Field>
                  <FieldLabel htmlFor="profile-name">Profile Name</FieldLabel>
                  <Input
                    id="profile-name"
                    type="text"
                    value={profileName}
                    onChange={(e) => setProfileName(e.target.value)}
                    required
                  />
                </Field>

                {authMethod === "github_app" ? (
                  <>
                    <Field>
                      <FieldLabel htmlFor="app-id">GitHub App ID</FieldLabel>
                      <Input
                        id="app-id"
                        type="number"
                        value={appId}
                        onChange={(e) => setAppId(e.target.value)}
                        placeholder="e.g. 123456"
                        required
                      />
                    </Field>

                    <Field>
                      <FieldLabel htmlFor="private-key">Private Key PEM</FieldLabel>
                      <Textarea
                        id="private-key"
                        rows={4}
                        value={privateKeyPem}
                        onChange={(e) => setPrivateKeyPem(e.target.value)}
                        placeholder="-----BEGIN RSA PRIVATE KEY-----&#10;...&#10;-----END RSA PRIVATE KEY-----"
                        className="font-mono text-[11px]"
                        required
                      />
                    </Field>
                  </>
                ) : (
                  <Field>
                    <FieldLabel htmlFor="provider-token">Personal Access Token (PAT)</FieldLabel>
                    <InputGroup>
                      <InputGroupInput
                        id="provider-token"
                        type={showToken ? "text" : "password"}
                        value={token}
                        onChange={(e) => setToken(e.target.value)}
                        placeholder="ghp_..."
                        required
                      />
                      <InputGroupAddon align="inline-end">
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          aria-label="Toggle token visibility"
                          onClick={() => setShowToken(!showToken)}
                          tabIndex={-1}
                        >
                          {showToken ? <EyeOff /> : <Eye />}
                        </Button>
                      </InputGroupAddon>
                    </InputGroup>
                  </Field>
                )}

                <div className="flex gap-3 pt-2">
                  <Button variant="outline" onClick={() => setCurrentStep(1)}>
                    <ArrowLeft data-icon="inline-start" />
                    Back
                  </Button>
                  <Button variant="outline" onClick={handleSkipProvider}>
                    Skip this step
                  </Button>
                  <Button
                    type="submit"
                    onMouseDown={(e) => e.preventDefault()}
                    disabled={createAuthProfileMutation.isPending}
                    className="flex-1"
                  >
                    {createAuthProfileMutation.isPending ? "Connecting..." : "Next: Safeguards"}
                    <ArrowRight data-icon="inline-end" />
                  </Button>
                </div>
              </FieldGroup>
            </form>
          )
        )}

        {/* Step 3: Global Scaling Safeguards */}
        {currentStep === 3 && (
          <form onSubmit={handleSafeguardsSubmit} noValidate className="mt-6 text-xs">
            <FieldGroup>
              <div>
                <h2 className="text-sm font-bold text-foreground ">
                  Step 3 of 5: Global Scaling Safeguards
                </h2>
                <p className="mt-0.5 text-muted-foreground ">
                  Configure supervisor-level guardrails to prevent host resource starvation.
                </p>
              </div>

              <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                <Field>
                  <FieldLabel htmlFor="max-runners">Total Allowed Runners</FieldLabel>
                  <FieldDescription>Maximum concurrent runners across all pools</FieldDescription>
                  <Input
                    id="max-runners"
                    type="number"
                    min={1}
                    max={100}
                    value={totalAllowedRunners}
                    onChange={(e) => setTotalAllowedRunners(Number(e.target.value))}
                    required
                  />
                </Field>

                <Field>
                  <FieldLabel htmlFor="idle-warm-pool">Warm Idle Reserve Ceiling</FieldLabel>
                  <FieldDescription>Max idle standby runners across all pools</FieldDescription>
                  <Input
                    id="idle-warm-pool"
                    type="number"
                    min={0}
                    max={50}
                    value={totalIdleWarmPool}
                    onChange={(e) => setTotalIdleWarmPool(Number(e.target.value))}
                    required
                  />
                </Field>

                <Field>
                  <FieldLabel htmlFor="shutdown-timeout">
                    Graceful Shutdown Timeout (seconds)
                  </FieldLabel>
                  <FieldDescription>Runner drain deadline upon SIGTERM / SIGINT</FieldDescription>
                  <Input
                    id="shutdown-timeout"
                    type="number"
                    min={30}
                    max={3600}
                    value={shutdownTimeoutSeconds}
                    onChange={(e) => setShutdownTimeoutSeconds(Number(e.target.value))}
                    required
                  />
                </Field>

                <Field>
                  <FieldLabel htmlFor="retention-days">Job History Retention (days)</FieldLabel>
                  <FieldDescription>Historical execution log prune interval</FieldDescription>
                  <Input
                    id="retention-days"
                    type="number"
                    min={1}
                    max={365}
                    value={jobRetentionDays}
                    onChange={(e) => setJobRetentionDays(Number(e.target.value))}
                    required
                  />
                </Field>
              </div>

              <div className="flex gap-3 pt-2">
                <Button variant="outline" onClick={() => setCurrentStep(2)}>
                  <ArrowLeft data-icon="inline-start" />
                  Back
                </Button>
                <Button variant="outline" onClick={handleSkipSafeguards}>
                  Keep defaults & continue
                </Button>
                <Button
                  type="submit"
                  onMouseDown={(e) => e.preventDefault()}
                  disabled={setAppSettingMutation.isPending}
                  className="flex-1"
                >
                  {setAppSettingMutation.isPending ? "Saving Safeguards..." : "Next: Initial Pool"}
                  <ArrowRight data-icon="inline-end" />
                </Button>
              </div>
            </FieldGroup>
          </form>
        )}

        {/* Step 4: Initial Runner Pool Setup & Overrides */}
        {currentStep === 4 &&
          (!createdAuthProfileId && !status?.authProfileExists ? (
            <div className="mt-6 text-xs">
              <div>
                <h2 className="text-sm font-bold text-foreground ">
                  Step 4 of 5: Initial Runner Pool Setup
                </h2>
                <p className="mt-0.5 text-muted-foreground ">
                  Configure your first auto-scaling runner pool, concurrency targets, and container
                  resource limits.
                </p>
              </div>

              <div className="rounded-xl border border-warning/30 bg-warning/10 p-4 text-warning ">
                <div className="flex items-start gap-3">
                  <Info className="mt-0.5 size-5 shrink-0 text-warning " />
                  <div className="flex flex-col gap-1">
                    <p className="font-semibold text-foreground ">
                      Git Authentication Profile Required
                    </p>
                    <p className="text-[11px] text-warning ">
                      Runner pools require a Git authentication profile to register runners with
                      your Git provider. Since the Git Auth step was skipped, initial pool setup
                      cannot be configured right now. You can configure pools later from the
                      Dashboard.
                    </p>
                  </div>
                </div>
              </div>

              <div className="flex gap-3 pt-2">
                <Button variant="outline" onClick={() => setCurrentStep(2)}>
                  <ArrowLeft data-icon="inline-start" />
                  Configure Git Profile
                </Button>
                <Button className="flex-1" onClick={handleSkipPool}>
                  Skip Pool Setup & Review
                  <ArrowRight data-icon="inline-end" />
                </Button>
              </div>
            </div>
          ) : (
            <form onSubmit={handlePoolSubmit} noValidate className="mt-6 text-xs">
              <FieldGroup>
                <div>
                  <h2 className="text-sm font-bold text-foreground ">
                    Step 4 of 5: Initial Runner Pool Setup
                  </h2>
                  <p className="mt-0.5 text-muted-foreground ">
                    Configure your first auto-scaling runner pool, concurrency targets, and
                    container resource limits.
                  </p>
                </div>

                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <poolForm.AppField name="poolName">
                    {(field) => (
                      <field.TextField
                        label="Pool Name"
                        id="pool-name"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <Field>
                    <FieldLabel htmlFor="pool-scope">Pool Scope</FieldLabel>
                    <Select
                      value={scope}
                      onValueChange={(v) => setScope(v as "repo" | "org")}
                      items={[
                        { value: "repo", label: "Repository Level (Single Repo)" },
                        { value: "org", label: "Organization Level (Org-wide Runners)" },
                      ]}
                    >
                      <SelectTrigger id="pool-scope">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectGroup>
                          <SelectItem value="repo">Repository Level (Single Repo)</SelectItem>
                          <SelectItem value="org">Organization Level (Org-wide Runners)</SelectItem>
                        </SelectGroup>
                      </SelectContent>
                    </Select>
                  </Field>

                  <poolForm.AppField name="repositoryUrl">
                    {(field) => (
                      <field.TextField
                        label="Repository / Organization URL"
                        id="repo-url"
                        type="url"
                        placeholder="https://github.com/my-org/my-repo"
                        className="sm:col-span-2"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <poolForm.AppField name="minIdleRunners">
                    {(field) => (
                      <field.TextField
                        label="Min Idle Runners"
                        id="min-idle"
                        type="number"
                        min={0}
                        max={20}
                        description="Warm standby containers ready for instant dispatch"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <poolForm.AppField name="maxConcurrency">
                    {(field) => (
                      <field.TextField
                        label="Max Concurrency"
                        id="max-concurrency"
                        type="number"
                        min={1}
                        max={50}
                        description="Peak simultaneous runner containers for this pool"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <poolForm.AppField name="labels">
                    {(field) => (
                      <field.TextField
                        label="Runner Labels"
                        id="runner-labels"
                        description="Comma-separated labels matched against workflow `runs-on`"
                        onBlurExtra={() => {
                          setLabelsTouched(true);
                          runPoolEvaluation();
                        }}
                      />
                    )}
                  </poolForm.AppField>

                  <poolForm.AppField name="runnerImage">
                    {(field) => (
                      <field.TextField
                        label="Runner Docker Image"
                        id="runner-image"
                        description="Base multi-arch image deployed for runner instances"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <poolForm.AppField name="cpuLimit">
                    {(field) => (
                      <field.TextField
                        label="CPU Limit"
                        id="cpu-limit"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <poolForm.AppField name="memoryLimit">
                    {(field) => (
                      <field.TextField
                        label="Memory Limit"
                        id="mem-limit"
                        onBlurExtra={() => runPoolEvaluation()}
                      />
                    )}
                  </poolForm.AppField>

                  <Field>
                    <FieldLabel htmlFor="mem-swap">Memory Swap</FieldLabel>
                    <Select
                      value={swapMode}
                      onValueChange={(v) => setSwapMode(v as typeof swapMode)}
                    >
                      <SelectTrigger id="mem-swap" className="w-full">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="match">None — match memory (hardened)</SelectItem>
                        <SelectItem value="default2x">2x memory (Docker default)</SelectItem>
                        <SelectItem value="unlimited">Unlimited</SelectItem>
                        <SelectItem value="custom">Custom…</SelectItem>
                      </SelectContent>
                    </Select>
                    {swapMode === "custom" && (
                      <poolForm.AppField name="swapCustom">
                        {(field) => (
                          <field.TextField
                            id="mem-swap-custom"
                            label="Custom swap value"
                            placeholder="total memory+swap, e.g. 8GB"
                            className="mt-2"
                            onBlurExtra={() => runPoolEvaluation()}
                          />
                        )}
                      </poolForm.AppField>
                    )}
                  </Field>

                  <Field>
                    <FieldLabel htmlFor="onb-pids">PIDs Limit</FieldLabel>
                    <Select
                      value={pidsMode}
                      onValueChange={(v) => setPidsMode(v as typeof pidsMode)}
                    >
                      <SelectTrigger id="onb-pids" className="w-full">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectGroup>
                          <SelectItem value="default">4096 · default</SelectItem>
                          <SelectItem value="strict">1024 · strict</SelectItem>
                          <SelectItem value="unlimited">Unlimited</SelectItem>
                          <SelectItem value="custom">Custom…</SelectItem>
                        </SelectGroup>
                      </SelectContent>
                    </Select>
                    {pidsMode === "custom" && (
                      <poolForm.AppField name="pidsCustom">
                        {(field) => (
                          <field.TextField
                            id="onb-pids-custom"
                            label="Custom process ceiling"
                            placeholder="max processes, e.g. 8192 (empty = unlimited)"
                            className="mt-2"
                            onBlurExtra={() => runPoolEvaluation()}
                          />
                        )}
                      </poolForm.AppField>
                    )}
                    <p className="text-muted-foreground text-xs">
                      Maximum processes per runner container. Bounds the blast radius of runaway
                      builds (fork bombs, recursive scripts) on the host.
                    </p>
                  </Field>
                </div>

                {/* Docker Policy (docs/05 §4 enforcement) */}
                <div className="rounded-xl border border-border/60 bg-muted/50 p-3.5 ">
                  <Field orientation="horizontal">
                    <FieldContent>
                      <FieldLabel htmlFor="allow-docker">Allow Docker in Container</FieldLabel>
                      <FieldDescription>
                        Exposes host Docker socket or runs DinD daemon inside worker containers.
                      </FieldDescription>
                    </FieldContent>
                    <Checkbox
                      id="allow-docker"
                      checked={effectiveAllowDocker}
                      disabled={isDockerLocked}
                      data-disabled={isDockerLocked || undefined}
                      onCheckedChange={(v) => setAllowDocker(v === true)}
                    />
                  </Field>
                  {isDockerLocked && (
                    <div className="mt-2 flex items-center gap-1.5 text-[10px] font-medium text-warning ">
                      <Info className="size-3 shrink-0" />
                      <span>
                        Locked to Enabled for {deducedProvider.toUpperCase()} runners: workflow
                        execution requires Docker containerization (docs/05 §4).
                      </span>
                    </div>
                  )}
                </div>

                {/* Renovate Bot Toggle */}
                <div className="rounded-xl border border-border/60 bg-muted/50 p-3.5 ">
                  <Field orientation="horizontal">
                    <FieldContent>
                      <FieldLabel htmlFor="enable-renovate">
                        Enable Renovate Dependency Automation
                      </FieldLabel>
                      <FieldDescription>
                        Schedule automated dependency scanning and PR creation directly on this
                        runner pool.
                      </FieldDescription>
                    </FieldContent>
                    <Checkbox
                      id="enable-renovate"
                      checked={renovateEnabled}
                      disabled={!FEATURES.renovate}
                      onCheckedChange={(v) => setRenovateEnabled(v === true)}
                    />
                  </Field>
                  {!FEATURES.renovate && (
                    <p className="mt-1 text-[11px] text-muted-foreground">
                      {FEATURE_DISABLED_HINT}
                    </p>
                  )}

                  {renovateEnabled && (
                    <div className="mt-3 grid grid-cols-1 gap-3 border-t border-border pt-3 sm:grid-cols-2">
                      <poolForm.AppField name="renovateCron">
                        {(field) => (
                          <field.TextField
                            label="Cron Schedule"
                            id="renovate-cron"
                            placeholder="0 2 * * *"
                            onBlurExtra={() => runPoolEvaluation()}
                          />
                        )}
                      </poolForm.AppField>
                      <poolForm.AppField name="renovateImage">
                        {(field) => (
                          <field.TextField
                            label="Renovate Image"
                            id="renovate-img"
                            onBlurExtra={() => runPoolEvaluation()}
                          />
                        )}
                      </poolForm.AppField>
                    </div>
                  )}
                </div>

                <div className="flex gap-3 pt-2">
                  <Button variant="outline" onClick={() => setCurrentStep(3)}>
                    <ArrowLeft data-icon="inline-start" />
                    Back
                  </Button>
                  <Button variant="outline" onClick={handleSkipPool}>
                    Skip this step
                  </Button>
                  <Button type="submit" onMouseDown={(e) => e.preventDefault()} className="flex-1">
                    Next: Review & Launch
                    <ArrowRight data-icon="inline-end" />
                  </Button>
                </div>
              </FieldGroup>
            </form>
          ))}

        {/* Step 5: Review & Confirm Launch */}
        {currentStep === 5 && (
          <form onSubmit={handleLaunchSubmit} noValidate className="mt-6 text-xs">
            <FieldGroup>
              <div>
                <h2 className="text-sm font-bold text-foreground ">
                  Step 5 of 5: Review & Launch Supervisor
                </h2>
                <p className="mt-0.5 text-muted-foreground ">
                  Verify system initialization settings before starting reconciliation control
                  loops.
                </p>
              </div>

              {/* Review Cards Grid */}
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                {/* Card 1: Admin */}
                <div className="rounded-xl border border-border bg-muted/50 p-3.5 ">
                  <div className="flex items-center gap-2 font-bold text-foreground ">
                    <ShieldCheck className="size-4 text-link " />
                    <span>Master Administrator</span>
                  </div>
                  <div className="mt-2 flex flex-col gap-1 text-muted-foreground ">
                    <div className="flex justify-between">
                      <span>Username:</span>
                      <span className="font-semibold text-foreground ">{adminValues.username}</span>
                    </div>
                    <div className="flex justify-between">
                      <span>Session:</span>
                      <span className="font-semibold text-success">Active</span>
                    </div>
                  </div>
                </div>

                {/* Card 2: Git Provider */}
                <div className="rounded-xl border border-border bg-muted/50 p-3.5 ">
                  <div className="flex items-center gap-2 font-bold text-foreground ">
                    <KeyRound
                      className={cn(
                        "size-4",
                        isGitProfileSkipped ? "text-muted-foreground" : "text-link",
                      )}
                    />
                    <span>Git Auth Profile</span>
                  </div>
                  {isGitProfileSkipped ? (
                    <div className="mt-2 text-muted-foreground italic ">
                      Skipped &mdash; not configured
                    </div>
                  ) : (
                    <div className="mt-2 flex flex-col gap-1 text-muted-foreground ">
                      <div className="flex justify-between">
                        <span>Profile Name:</span>
                        <span className="font-semibold text-foreground ">{profileName}</span>
                      </div>
                      <div className="flex justify-between">
                        <span>Method:</span>
                        <span className="font-semibold uppercase text-foreground ">
                          {authMethod}
                        </span>
                      </div>
                    </div>
                  )}
                </div>

                {/* Card 3: Safeguards */}
                <div className="rounded-xl border border-border bg-muted/50 p-3.5 ">
                  <div className="flex items-center gap-2 font-bold text-foreground ">
                    <Sliders className="size-4 text-link " />
                    <span>Global Constraints</span>
                  </div>
                  <div className="mt-2 flex flex-col gap-1 text-muted-foreground ">
                    <div className="flex justify-between">
                      <span>Max Runners:</span>
                      <span className="font-semibold text-foreground ">{totalAllowedRunners}</span>
                    </div>
                    <div className="flex justify-between">
                      <span>Warm Idle Pool:</span>
                      <span className="font-semibold text-foreground ">{totalIdleWarmPool}</span>
                    </div>
                    <div className="flex justify-between">
                      <span>Shutdown Timeout:</span>
                      <span className="font-semibold text-foreground ">
                        {shutdownTimeoutSeconds}s
                      </span>
                    </div>
                  </div>
                </div>

                {/* Card 4: Initial Pool */}
                <div className="rounded-xl border border-border bg-muted/50 p-3.5 ">
                  <div className="flex items-center gap-2 font-bold text-foreground ">
                    <Server
                      className={cn(
                        "size-4",
                        isPoolSkipped ? "text-muted-foreground" : "text-link",
                      )}
                    />
                    <span>
                      {isPoolSkipped ? "Initial Pool" : `Initial Pool: ${poolValues.poolName}`}
                    </span>
                  </div>
                  {isPoolSkipped ? (
                    <div className="mt-2 text-muted-foreground italic ">
                      Skipped &mdash; no pool created
                    </div>
                  ) : (
                    <div className="mt-2 flex flex-col gap-1 text-muted-foreground ">
                      <div className="flex justify-between">
                        <span>Target URL:</span>
                        <span className="max-w-[120px] truncate font-semibold text-foreground ">
                          {poolValues.repositoryUrl}
                        </span>
                      </div>
                      <div className="flex justify-between">
                        <span>Concurrency:</span>
                        <span className="font-semibold text-foreground ">
                          {toIntOrZero(poolValues.minIdleRunners)} idle /{" "}
                          {toIntOrZero(poolValues.maxConcurrency)} max
                        </span>
                      </div>
                      <div className="flex justify-between">
                        <span>Docker Access:</span>
                        <span className="font-semibold text-success">
                          {effectiveAllowDocker ? "Enabled" : "Disabled"}
                        </span>
                      </div>
                      <div className="flex justify-between">
                        <span>Memory:</span>
                        <span className="font-semibold text-foreground ">
                          {poolValues.memoryLimit || "4GB"} +{" "}
                          {swapMode === "match"
                            ? "no swap"
                            : swapMode === "default2x"
                              ? `${poolValues.memoryLimit || "4GB"} swap (2x)`
                              : swapMode === "unlimited"
                                ? "unlimited swap"
                                : `${poolValues.swapCustom || "?"} swap`}
                        </span>
                      </div>
                      <div className="flex justify-between">
                        <span>Renovate:</span>
                        <span className="font-semibold text-foreground ">
                          {renovateEnabled ? poolValues.renovateCron : "Disabled"}
                        </span>
                      </div>
                    </div>
                  )}
                </div>
              </div>

              <div className="rounded-xl border border-success/30 bg-success/10 p-3 text-success ">
                <div className="flex items-center gap-2 font-semibold">
                  <Rocket className="size-4" />
                  <span>{hasPoolToLaunch ? "Ready to Launch" : "Ready to Finish Setup"}</span>
                </div>
                <p className="mt-1 text-[11px] text-success ">
                  {hasPoolToLaunch
                    ? "Upon confirmation, the supervisor reconciler will start immediately, register runner containers with your Git provider, and transition to the live dashboard."
                    : "Upon confirmation, system initialization will be completed and you will transition to the dashboard where you can configure providers and pools at any time."}
                </p>
              </div>

              <div className="flex gap-3 pt-2">
                <Button variant="outline" onClick={() => setCurrentStep(4)}>
                  <ArrowLeft data-icon="inline-start" />
                  Back
                </Button>
                <Button
                  type="submit"
                  disabled={createPoolMutation.isPending || completeOnboardingMutation.isPending}
                  className="flex-1 bg-success text-success-foreground hover:bg-success/80"
                >
                  <Rocket data-icon="inline-start" />
                  {createPoolMutation.isPending || completeOnboardingMutation.isPending
                    ? "Completing Setup..."
                    : hasPoolToLaunch
                      ? "Confirm & Launch Supervisor"
                      : "Finish & Open Dashboard"}
                </Button>
              </div>
            </FieldGroup>
          </form>
        )}
      </Card>
    </main>
  );
}
