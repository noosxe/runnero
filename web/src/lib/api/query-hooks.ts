import { Code, ConnectError } from "@connectrpc/connect";
import { useEffect } from "react";
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import {
  authClient,
  userClient,
  poolClient,
  authProfileClient,
  onboardingClient,
  analyticsClient,
  logClient,
  renovateClient,
  imageClient,
} from "./transport";
import { runPasskeyEnrollment, runPasskeyLogin } from "../passkey";

export const queryKeys = {
  onboardingStatus: ["onboarding", "status"] as const,
  appSettings: ["onboarding", "settings"] as const,
  session: ["auth", "session"] as const,
  sessions: ["auth", "sessions"] as const,
  users: ["auth", "users"] as const,
  passkeys: ["auth", "passkeys"] as const,
  pools: ["pools"] as const,
  pool: (id: bigint) => ["pools", id.toString()] as const,
  authProfiles: ["authProfiles"] as const,
  systemStats: ["analytics", "systemStats"] as const,
  jobHistory: (params?: {
    poolId?: bigint;
    limit?: number;
    offset?: number;
    search?: string;
    status?: string;
  }) =>
    [
      "analytics",
      "jobHistory",
      {
        poolId: params?.poolId?.toString(),
        limit: params?.limit,
        offset: params?.offset,
        search: params?.search,
        status: params?.status,
      },
    ] as const,
  runners: (poolId: bigint) => ["pools", poolId.toString(), "runners"] as const,
  runnerLogs: (runnerId: string) => ["logs", runnerId] as const,
  supervisorBoots: ["logs", "supervisor"] as const,
  removalRecords: (filters: {
    poolId?: bigint;
    runnerId?: string;
    reason?: string;
    since?: string;
    until?: string;
  }) =>
    [
      "logs",
      "removals",
      {
        poolId: filters.poolId?.toString(),
        runnerId: filters.runnerId,
        reason: filters.reason,
        since: filters.since,
        until: filters.until,
      },
    ] as const,
  jobRecord: (jobId: bigint) => ["analytics", "jobRecord", jobId.toString()] as const,
  imageUpdates: (poolId?: bigint) => ["imageUpdates", poolId?.toString() ?? "all"] as const,
  renovateStatus: (poolId: bigint) => ["renovate", "status", poolId.toString()] as const,
  renovateHistory: (poolId: bigint, limit?: number, offset?: number) =>
    ["renovate", "history", poolId.toString(), { limit, offset }] as const,
  discoverTargets: (authProfileId: bigint, scope: string) =>
    ["pools", "discoverTargets", authProfileId.toString(), scope] as const,
};

// Onboarding Service Hooks
export function useOnboardingStatus() {
  return useQuery({
    queryKey: queryKeys.onboardingStatus,
    queryFn: async () => {
      const res = await onboardingClient.getOnboardingStatus({});
      return res;
    },
    staleTime: 30_000,
  });
}

export function useAppSettings(enabled = true) {
  return useQuery({
    queryKey: queryKeys.appSettings,
    queryFn: async () => {
      const res = await onboardingClient.getAppSettings({});
      return res.settings;
    },
    // Admin-bucket RPC (docs/35 section 2.2): viewer sessions must not
    // fire it from admin-only pages, so the caller gates with useIsAdmin.
    enabled,
  });
}

export function useSetAppSetting() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof onboardingClient.setAppSetting>[0]) => {
      return await onboardingClient.setAppSetting(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.appSettings });
    },
  });
}

export function useCompleteOnboarding() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async () => {
      return await onboardingClient.completeOnboarding({});
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.onboardingStatus });
      queryClient.invalidateQueries({ queryKey: queryKeys.session });
    },
  });
}

// Direct Query Helpers (used for route guards and preloading)
//
// CONTRACT (RUN-243): this fetcher FAILS CLOSED. A failed GetOnboardingStatus RPC
// propagates the error to the caller — it must never synthesize a fresh-install
// default (adminCreated=false), because route guards would then treat a live,
// fully onboarded server as an unbootstrapped one and strand the operator on the
// onboarding wizard (one transient network error, e.g. a tailscale blip). A fresh
// install is identified exclusively by a SUCCESSFUL response with adminCreated=false.
// Route guards render GuardErrorPage (web/src/routes/guard-error.tsx) on failure.
//
// Both guard fetchers use qc.query, not ensureQueryData: ensureQueryData returns
// cached data even after invalidateQueries, so a mutation that invalidates and
// then navigates (CompleteOnboarding -> "/") would have the guard decide on the
// pre-mutation status. qc.query treats an invalidated entry as stale and joins
// the background refetch the invalidation started.
export async function fetchOnboardingStatus(qc: QueryClient) {
  return await qc.query({
    queryKey: queryKeys.onboardingStatus,
    queryFn: async () => {
      const res = await onboardingClient.getOnboardingStatus({});
      return res;
    },
    staleTime: 30_000,
  });
}

export async function fetchSession(qc: QueryClient) {
  try {
    return await qc.query({
      queryKey: queryKeys.session,
      queryFn: async () => {
        const res = await authClient.getSession({});
        return res;
      },
      staleTime: 60_000,
    });
  } catch {
    return null;
  }
}

// Auth Service Hooks
export function useSession() {
  return useQuery({
    queryKey: queryKeys.session,
    queryFn: async () => {
      const res = await authClient.getSession({});
      return res;
    },
    retry: false,
    staleTime: 60_000,
  });
}

// Live role check (RUN-236, docs/35 §2.4): drives admin-only UI
// affordances. The session is resolved fresh by the interceptor on every
// request, so this reflects role changes after the next query fetch - the
// UI gates rendering, the server remains the enforcement point.
export function useIsAdmin(): boolean {
  const { data: session } = useSession();
  return session?.role === "admin";
}

export function useLogin() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof authClient.login>[0]) => {
      return await authClient.login(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.session });
    },
  });
}

export function useLogout() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async () => {
      return await authClient.logout({});
    },
    onSettled: () => {
      queryClient.setQueryData(queryKeys.session, null);
      queryClient.invalidateQueries({ queryKey: queryKeys.session });
      queryClient.removeQueries({ queryKey: queryKeys.sessions });
    },
  });
}

// User management hooks (RUN-236, docs/35 section 2.3): the admin-only
// UserService surface. All five procedures are admin-bucket server-side.
export function useUsers() {
  return useQuery({
    queryKey: queryKeys.users,
    queryFn: async () => {
      const res = await userClient.listUsers({});
      return res.users;
    },
  });
}

function useInvalidateUsers() {
  const queryClient = useQueryClient();
  return () => {
    queryClient.invalidateQueries({ queryKey: queryKeys.users });
    queryClient.invalidateQueries({ queryKey: queryKeys.session });
  };
}

export function useCreateUser() {
  const invalidate = useInvalidateUsers();
  return useMutation({
    mutationFn: async (req: Parameters<typeof userClient.createUser>[0]) => {
      return await userClient.createUser(req);
    },
    onSuccess: invalidate,
  });
}

export function useSetUserRole() {
  const invalidate = useInvalidateUsers();
  return useMutation({
    mutationFn: async (req: Parameters<typeof userClient.setUserRole>[0]) => {
      return await userClient.setUserRole(req);
    },
    onSuccess: invalidate,
  });
}

export function useSetUserPassword() {
  return useMutation({
    mutationFn: async (req: Parameters<typeof userClient.setUserPassword>[0]) => {
      return await userClient.setUserPassword(req);
    },
  });
}

export function useDeleteUser() {
  const invalidate = useInvalidateUsers();
  return useMutation({
    mutationFn: async (req: Parameters<typeof userClient.deleteUser>[0]) => {
      return await userClient.deleteUser(req);
    },
    onSuccess: invalidate,
  });
}

// Session control hooks (docs/32 section 3.5): the Security tab lists the
// caller's sessions and revokes individual rows or all others.
export function useSessions() {
  return useQuery({
    queryKey: queryKeys.sessions,
    queryFn: async () => {
      const res = await authClient.listSessions({});
      return res.sessions;
    },
  });
}

export function useRevokeSession() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (sessionId: bigint) => {
      return await authClient.revokeSession({ sessionId });
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.sessions });
    },
  });
}

export function useRevokeOtherSessions() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async () => {
      return await authClient.revokeOtherSessions({});
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.sessions });
    },
  });
}

export function useChangePassword() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof authClient.changePassword>[0]) => {
      return await authClient.changePassword(req);
    },
    onSuccess: () => {
      // Other sessions were revoked server-side; refresh the list.
      void queryClient.invalidateQueries({ queryKey: queryKeys.sessions });
    },
  });
}

// Passkey hooks (RUN-248, docs/34): ceremony runners live in lib/passkey so the
// React layer only wires them to state and cache invalidation.
export function usePasskeys() {
  return useQuery({
    queryKey: queryKeys.passkeys,
    queryFn: async () => {
      const res = await authClient.listPasskeys({});
      return res.passkeys;
    },
  });
}

export function useEnrollPasskey() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ currentPassword, name }: { currentPassword: string; name: string }) => {
      return await runPasskeyEnrollment(currentPassword, name);
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.passkeys });
    },
  });
}

export function useRenamePasskey() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof authClient.renamePasskey>[0]) => {
      return await authClient.renamePasskey(req);
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.passkeys });
    },
  });
}

export function useDeletePasskey() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (id: bigint) => {
      return await authClient.deletePasskey({ id });
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.passkeys });
    },
  });
}

export function usePasskeyLogin() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async () => {
      return await runPasskeyLogin();
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.session });
    },
  });
}

export function useSetupAdmin() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof authClient.setupAdmin>[0]) => {
      return await authClient.setupAdmin(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.session });
      queryClient.invalidateQueries({ queryKey: queryKeys.onboardingStatus });
    },
  });
}

// Pool Service Hooks
export function usePools() {
  return useQuery({
    queryKey: queryKeys.pools,
    queryFn: async () => {
      const res = await poolClient.listPools({});
      return res.pools;
    },
    staleTime: 5_000,
  });
}

export function useCreatePool() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof poolClient.createPool>[0]) => {
      return await poolClient.createPool(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
      queryClient.invalidateQueries({ queryKey: queryKeys.onboardingStatus });
      queryClient.invalidateQueries({ queryKey: queryKeys.systemStats });
    },
  });
}

export function useUpdatePool() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof poolClient.updatePool>[0]) => {
      return await poolClient.updatePool(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
      queryClient.invalidateQueries({ queryKey: queryKeys.systemStats });
    },
  });
}

export function useDeletePool() {
  const queryClient = useQueryClient();
  return useMutation({
    // `drainGraceful` keeps busy runners alive until their job finishes
    // (RUN-127, docs/25 §4.7); the default preserves hard terminate.
    mutationFn: async ({ id, drainGraceful }: { id: bigint; drainGraceful?: boolean }) => {
      return await poolClient.deletePool({ id, drainGraceful: drainGraceful ?? false });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
      queryClient.invalidateQueries({ queryKey: queryKeys.systemStats });
    },
  });
}

export function useRunners(poolId: bigint) {
  return useQuery({
    queryKey: queryKeys.runners(poolId),
    queryFn: async () => {
      const res = await poolClient.listRunners({ poolId });
      return res.runners;
    },
    enabled: poolId > 0n,
    staleTime: 3_000,
  });
}

export function useTerminateRunner() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ poolId, containerId }: { poolId: bigint; containerId: string }) => {
      return await poolClient.terminateRunner({ poolId, containerId });
    },
    onSuccess: (_, vars) => {
      queryClient.invalidateQueries({ queryKey: queryKeys.runners(vars.poolId) });
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
      queryClient.invalidateQueries({ queryKey: queryKeys.systemStats });
    },
  });
}

export function useDiscoverTargets(authProfileId: bigint, scope: string) {
  return useQuery({
    queryKey: queryKeys.discoverTargets(authProfileId, scope),
    queryFn: async () => {
      const res = await poolClient.discoverTargets({
        authProfileId,
        scope,
      });
      return {
        targets: res.targets,
        installUrl: res.installUrl,
        installations: res.installations,
      };
    },
    enabled: authProfileId > 0n && !!scope,
    staleTime: 60_000,
    refetchOnWindowFocus: true,
  });
}

// Auth Profile Service Hooks
export function useAuthProfiles(enabled = true) {
  return useQuery({
    queryKey: queryKeys.authProfiles,
    queryFn: async () => {
      const res = await authProfileClient.listAuthProfiles({});
      return res.profiles;
    },
    // Admin-bucket RPC (docs/35 section 2.2): viewer sessions must not
    // fire it from pages that merely badge auth-profile existence, so
    // callers gate with useIsAdmin.
    enabled,
  });
}

export function useCreateAuthProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof authProfileClient.createAuthProfile>[0]) => {
      return await authProfileClient.createAuthProfile(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.authProfiles });
      queryClient.invalidateQueries({ queryKey: queryKeys.onboardingStatus });
    },
  });
}

// Rotates secrets / renames an existing auth profile (docs/17). Blank secret
// fields are intentionally transmitted as empty: the server treats them as
// "keep the existing encrypted secret" (write-only model, no read-back).
export function useUpdateAuthProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (req: Parameters<typeof authProfileClient.updateAuthProfile>[0]) => {
      return await authProfileClient.updateAuthProfile(req);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.authProfiles });
    },
  });
}

export function useDeleteAuthProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (id: bigint) => {
      return await authProfileClient.deleteAuthProfile({ id });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.authProfiles });
    },
  });
}

// Analytics Service Hooks

// The backend's default stats timeframe (internal/server/analytics.go clamps
// <=0 to 24): WatchDashboard snapshots and the dashboard page's initial view
// both operate on 24h. Shared so the live-stream cache write (streaming-hooks)
// targets exactly the entry this default reads.
export const DEFAULT_STATS_TIMEFRAME_HOURS = 24;

export function useSystemStats(timeframeHours = DEFAULT_STATS_TIMEFRAME_HOURS) {
  return useQuery({
    queryKey: [...queryKeys.systemStats, timeframeHours] as const,
    queryFn: async () => {
      const res = await analyticsClient.getSystemStats({ timeframeHours });
      return res;
    },
    staleTime: 5_000,
  });
}

export function useJobHistory(params?: {
  poolId?: bigint;
  limit?: number;
  offset?: number;
  search?: string;
  status?: string;
}) {
  const poolId = params?.poolId ?? 0n;
  const limit = params?.limit ?? 25;
  const offset = params?.offset ?? 0;
  const search = params?.search ?? "";
  const status = params?.status ?? "";

  return useQuery({
    queryKey: queryKeys.jobHistory({ poolId, limit, offset, search, status }),
    queryFn: async () => {
      const res = await analyticsClient.getJobHistory({
        poolId,
        limit,
        offset,
        search,
        status,
      });
      return res;
    },
    staleTime: 5_000,
  });
}

export function useJobRecord(jobId?: bigint) {
  return useQuery({
    queryKey: queryKeys.jobRecord(jobId ?? 0n),
    queryFn: async () => {
      const res = await analyticsClient.getJobRecord({ jobId: jobId ?? 0n });
      return res.job;
    },
    enabled: Boolean(jobId && jobId > 0n),
  });
}

// Historical Logs Hook
export function useRunnerLogs(runnerId: string, enabled = true) {
  return useQuery({
    queryKey: queryKeys.runnerLogs(runnerId),
    queryFn: async () => {
      const res = await logClient.getRunnerLogs({ runnerId });
      return res.lines;
    },
    enabled: enabled && runnerId.length > 0,
  });
}

// Supervisor Boot Log Hooks (RUN-218/RUN-219, docs/29 §5.3)
export function useSupervisorBoots() {
  return useQuery({
    queryKey: queryKeys.supervisorBoots,
    queryFn: async () => {
      const res = await logClient.listSupervisorLogs({});
      return res.boots;
    },
  });
}

export interface RemovalRecordFilters {
  poolId?: bigint;
  runnerId?: string;
  reason?: string;
  since?: string;
  until?: string;
}

// Cursor-paginated removal records (server caps page size; cursor is the
// previous page's last record timestamp, empty string = first page).
export function useRemovalRecords(filters: RemovalRecordFilters) {
  return useInfiniteQuery({
    queryKey: queryKeys.removalRecords(filters),
    queryFn: async ({ pageParam }) => {
      const res = await logClient.listRemovalRecords({
        poolId: filters.poolId ?? 0n,
        runnerId: filters.runnerId ?? "",
        reason: filters.reason ?? "",
        since: filters.since ?? "",
        until: filters.until ?? "",
        cursor: pageParam,
      });
      return res;
    },
    initialPageParam: "",
    getNextPageParam: (lastPage) => lastPage.nextCursor || undefined,
  });
}

// Image Update Service Hooks (RUN-62)
// A pull runs in the background after PullImage returns, so the list is polled
// while it reports one, and only then: a constant poll would keep an unattended
// page's session alive (docs/03 §6). A pull started elsewhere is picked up when
// the page becomes visible or the window gets focus. Polling also gives up on an
// expired session, or once requests have failed for long enough that a restart
// is not the explanation.
export const IMAGE_PULL_POLL_MS = 2000;
export const IMAGE_PULL_GIVE_UP_MS = 60_000;

export function useImageUpdates(poolId?: bigint) {
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: queryKeys.imageUpdates(poolId),
    queryFn: async () => {
      const res = await imageClient.listImageUpdates({ poolId: poolId ?? 0n });
      return res.updates;
    },
    refetchInterval: ({ state }) => {
      if (!state.data?.some((u) => u.status === "pulling")) return false;
      if (state.status === "error") {
        const expired = ConnectError.from(state.error).code === Code.Unauthenticated;
        if (expired || state.errorUpdatedAt - state.dataUpdatedAt >= IMAGE_PULL_GIVE_UP_MS) {
          return false;
        }
      }
      return IMAGE_PULL_POLL_MS;
    },
    refetchOnWindowFocus: "always",
  });

  // React Query's own focus refetch only follows page visibility, which does not
  // change when the user turns to a window that was visible all along.
  // (Refetching through the client leaves the query result's tracked properties
  // alone.)
  useEffect(() => {
    const onFocus = () =>
      void queryClient.refetchQueries(
        { queryKey: queryKeys.imageUpdates(poolId), exact: true },
        { cancelRefetch: false },
      );
    window.addEventListener("focus", onFocus);
    return () => window.removeEventListener("focus", onFocus);
  }, [queryClient, poolId]);

  return query;
}

export function useCheckImageUpdate() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (poolId: bigint) => {
      return await imageClient.checkImageUpdate({ poolId });
    },
    // Returned so the mutation stays pending until the list is fresh.
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
      return queryClient.invalidateQueries({ queryKey: ["imageUpdates"] });
    },
  });
}

export function usePullImage() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (poolId: bigint) => {
      return await imageClient.pullImage({ poolId });
    },
    // Returned so the mutation stays pending until the list shows the pull.
    // Also after an error: the pull may have started before the call failed.
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
      return queryClient.invalidateQueries({ queryKey: ["imageUpdates"] });
    },
  });
}

export function useDismissImageUpdate() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (id: bigint) => {
      return await imageClient.dismissImageUpdate({ id });
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["imageUpdates"] });
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
    },
  });
}

// Renovate Service Hooks
export function useRenovateStatus(
  poolId: bigint,
  options?: { enabled?: boolean; refetchInterval?: number | false },
) {
  return useQuery({
    queryKey: queryKeys.renovateStatus(poolId),
    queryFn: async () => {
      return await renovateClient.getRenovateStatus({ poolId });
    },
    enabled: options?.enabled ?? poolId > 0n,
    refetchInterval: options?.refetchInterval,
  });
}

export function useRenovateHistory(
  poolId: bigint,
  limit = 10,
  offset = 0,
  options?: { enabled?: boolean },
) {
  return useQuery({
    queryKey: queryKeys.renovateHistory(poolId, limit, offset),
    queryFn: async () => {
      return await renovateClient.listRenovateHistory({ poolId, limit, offset });
    },
    enabled: options?.enabled ?? poolId > 0n,
  });
}

export function useTriggerRenovateRun() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (poolId: bigint) => {
      return await renovateClient.triggerRenovateRun({ poolId });
    },
    onSuccess: (_, poolId) => {
      queryClient.invalidateQueries({ queryKey: queryKeys.renovateStatus(poolId) });
      queryClient.invalidateQueries({ queryKey: ["renovate", "history", poolId.toString()] });
      queryClient.invalidateQueries({ queryKey: queryKeys.pools });
    },
  });
}
