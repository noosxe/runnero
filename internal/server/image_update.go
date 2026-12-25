package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/distribution/reference"
	"github.com/noosxe/runnero/internal/config"
	"github.com/noosxe/runnero/internal/db"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
	"github.com/noosxe/runnero/internal/redact"
	"google.golang.org/protobuf/proto"
)

// Image update statuses reported in ImageUpdate.status (docs/03 §6).
const (
	imageStatusAvailable = "available"
	imageStatusPulling   = "pulling"
	imageStatusPulled    = "pulled"
	imageStatusFailed    = "failed"
)

const (
	imagePullTimeout = 15 * time.Minute
)

// imageKey is the image a reference names, however it is spelled: without a tag
// it means "latest", and without a registry Docker Hub.
func imageKey(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	return reference.TagNameOnly(named).String()
}

// runningPull is an image pull that has not ended yet.
type runningPull struct {
	// id is the notification the pull started from, or a fresh one.
	id        int64
	image     string
	digest    string
	startedAt string
	// mark is the next notification ID when the pull started: notifications
	// below it were recorded before, so the pull fetched what they announce.
	mark int64
	// pulledBefore is the image's success count when the pull started.
	pulledBefore uint64
}

// ImageUpdateDatabase defines database operations needed for image update notifications.
type ImageUpdateDatabase interface {
	ListRunnerPools(ctx context.Context) ([]db.RunnerPool, error)
	GetRunnerPoolById(ctx context.Context, id int64) (db.RunnerPool, error)
	CreateAuditLog(ctx context.Context, arg db.CreateAuditLogParams) (db.AuditLog, error)
}

// ImagePuller defines the container runtime image pulling interface.
type ImagePuller interface {
	PullImage(ctx context.Context, image string) error
}

// LocalImageInspector inspects images currently stored in the local container daemon.
type LocalImageInspector interface {
	GetLocalImageDigest(ctx context.Context, image string) (string, error)
}

// RegistryChecker queries remote OCI/Docker v2 distribution registries for latest image manifests.
type RegistryChecker interface {
	GetRemoteImageDigest(ctx context.Context, imageRef string) (string, error)
}

// ImageUpdateOption configures the ImageUpdateService.
type ImageUpdateOption func(*ImageUpdateService)

// WithLocalInspector sets the local image inspector.
func WithLocalInspector(inspector LocalImageInspector) ImageUpdateOption {
	return func(s *ImageUpdateService) {
		s.inspector = inspector
	}
}

// WithRegistryChecker sets the remote registry checker.
func WithRegistryChecker(checker RegistryChecker) ImageUpdateOption {
	return func(s *ImageUpdateService) {
		s.registry = checker
	}
}

// WithSyncPull forces PullImage to execute synchronously (useful for test determinism).
func WithSyncPull(syncPull bool) ImageUpdateOption {
	return func(s *ImageUpdateService) {
		s.syncPull = syncPull
	}
}

// WithOnPullComplete sets a callback for when an image pull finishes (both sync and async).
func WithOnPullComplete(fn func(poolID int64, err error)) ImageUpdateOption {
	return func(s *ImageUpdateService) {
		s.onPullComplete = fn
	}
}

// WithLogger sets the logger for image update operations.
func WithLogger(logger *slog.Logger) ImageUpdateOption {
	return func(s *ImageUpdateService) {
		s.logger = logger
	}
}

// ImageUpdateService implements supervisorv1connect.ImageUpdateServiceHandler.
type ImageUpdateService struct {
	supervisorv1connect.UnimplementedImageUpdateServiceHandler
	db             ImageUpdateDatabase
	puller         ImagePuller
	inspector      LocalImageInspector
	registry       RegistryChecker
	logger         *slog.Logger
	syncPull       bool
	onPullComplete func(poolID int64, err error)
	mu             sync.RWMutex
	// updates holds each pool's notification or last pull result, and pulls the
	// pulls still running. Both are in memory only, so a supervisor restart
	// forgets them and never leaves a pool stuck in "pulling".
	updates map[int64]*supervisorv1.ImageUpdate
	pulls   map[int64]runningPull
	nextID  int64
	// pulled counts successful pulls per image, so that whatever was in
	// flight during one can tell that it is out of date.
	pulled map[string]uint64
}

// NewImageUpdateService creates an ImageUpdateService instance.
func NewImageUpdateService(database ImageUpdateDatabase, puller ImagePuller, opts ...ImageUpdateOption) *ImageUpdateService {
	s := &ImageUpdateService{
		db:      database,
		puller:  puller,
		updates: make(map[int64]*supervisorv1.ImageUpdate),
		pulls:   make(map[int64]runningPull),
		pulled:  make(map[string]uint64),
		nextID:  1,
		logger:  slog.Default(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// FlagUpdate manually or programmatically records that a pool has a newer image available.
func (s *ImageUpdateService) FlagUpdate(poolID int64, currentImage, latestDigest string) *supervisorv1.ImageUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := s.nextID
	s.nextID++

	up := &supervisorv1.ImageUpdate{
		Id:           id,
		PoolId:       poolID,
		CurrentImage: currentImage,
		LatestDigest: latestDigest,
		Status:       imageStatusAvailable,
		CheckedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	s.updates[poolID] = up
	return up
}

// effectiveImage is the image a pool runs: its own, or the default the
// container provider falls back to.
func effectiveImage(p db.RunnerPool) string {
	if img := strings.TrimSpace(p.RunnerImage); img != "" {
		return img
	}
	return config.DefaultRunnerImage
}

// view returns a copy of a pool's image state as clients see it, or nil if
// there is none. A running pull overrides whatever notification is stored.
// The caller holds s.mu.
func (s *ImageUpdateService) view(poolID int64) *supervisorv1.ImageUpdate {
	var res *supervisorv1.ImageUpdate
	if up, ok := s.updates[poolID]; ok {
		res = proto.CloneOf(up)
	}
	run, running := s.pulls[poolID]
	if !running {
		return res
	}
	if res == nil {
		res = &supervisorv1.ImageUpdate{
			Id:           run.id,
			PoolId:       poolID,
			CurrentImage: run.image,
			LatestDigest: run.digest,
			CheckedAt:    run.startedAt,
		}
	}
	res.Status = imageStatusPulling
	res.Error = ""
	return res
}

// CheckImageUpdate checks whether a newer runner image is available for a pool (docs/01 §2.3, docs/03 §6, RUN-66).
func (s *ImageUpdateService) CheckImageUpdate(ctx context.Context, req *connect.Request[supervisorv1.CheckImageUpdateRequest]) (*connect.Response[supervisorv1.CheckImageUpdateResponse], error) {
	poolID := req.Msg.PoolId
	if poolID <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid pool_id is required"))
	}

	p, err := s.db.GetRunnerPoolById(ctx, poolID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("runner pool %d not found: %w", poolID, err))
	}

	imageRef := effectiveImage(p)
	key := imageKey(imageRef)

	// Digests read while a pull of this image succeeded may describe the image
	// it replaced: they are read again, once.
	var localDigest, remoteDigest string
	for attempt := 1; ; attempt++ {
		s.mu.RLock()
		pulledBefore := s.pulled[key]
		s.mu.RUnlock()

		localDigest, remoteDigest, err = s.readDigests(ctx, imageRef)
		if err != nil {
			return nil, err
		}

		s.mu.Lock()
		if s.pulled[key] == pulledBefore {
			break
		}
		s.mu.Unlock()
		if attempt == 2 {
			return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("image %q changed while it was checked; check again", imageRef))
		}
	}
	defer s.mu.Unlock()

	// If local digest is known and matches remote registry digest, image is fully up to date!
	if localDigest != "" && remoteDigest != "" && localDigest == remoteDigest {
		delete(s.updates, poolID)
		return connect.NewResponse(&supervisorv1.CheckImageUpdateResponse{
			UpdateAvailable: false,
			Update:          nil,
		}), nil
	}

	// Update is available! (either local != remote or local is absent)
	id := s.nextID
	s.nextID++

	up := &supervisorv1.ImageUpdate{
		Id:           id,
		PoolId:       poolID,
		CurrentImage: imageRef,
		LatestDigest: remoteDigest,
		Status:       imageStatusAvailable,
		CheckedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	s.updates[poolID] = up

	return connect.NewResponse(&supervisorv1.CheckImageUpdateResponse{
		UpdateAvailable: true,
		Update:          s.view(poolID),
	}), nil
}

// readDigests reads the image's digest on the Docker host, empty if unknown,
// and in the registry.
func (s *ImageUpdateService) readDigests(ctx context.Context, imageRef string) (local, remote string, err error) {
	if s.inspector != nil {
		local, _ = s.inspector.GetLocalImageDigest(ctx, imageRef)
	}

	if s.registry != nil {
		remote, err = s.registry.GetRemoteImageDigest(ctx, imageRef)
		if err != nil {
			return "", "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry check failed for %q: %w", imageRef, err))
		}
		return local, remote, nil
	}

	// Fallback when no registry checker configured
	remote = imageRef
	if strings.Contains(imageRef, ":") {
		parts := strings.Split(imageRef, ":")
		remote = parts[0] + ":latest"
	}
	return local, remote, nil
}

// PullImage triggers pulling the latest image for a pool. The pull outlives the
// request; ListImageUpdates reports "pulling" until it ends, then "pulled" or
// "failed". A request for a pool that is already pulling starts nothing.
func (s *ImageUpdateService) PullImage(ctx context.Context, req *connect.Request[supervisorv1.PullImageRequest]) (*connect.Response[supervisorv1.PullImageResponse], error) {
	poolID := req.Msg.PoolId
	if poolID <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid pool_id is required"))
	}

	p, err := s.db.GetRunnerPoolById(ctx, poolID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("runner pool %d not found: %w", poolID, err))
	}
	image := effectiveImage(p)

	if !s.startPull(poolID, image) {
		return connect.NewResponse(&supervisorv1.PullImageResponse{
			Success: true,
			Message: fmt.Sprintf("Image pull already in progress for pool %s", p.Name),
		}), nil
	}

	recordAuditLog(ctx, s.db, "image.pull", "runner_pool", &poolID, map[string]any{
		"pool_name": p.Name,
		"image":     image,
	})

	if s.syncPull {
		if err := s.executePull(ctx, poolID, p.Name, image); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("pulling image %q: %s", image, pullErrorMessage(image, err)))
		}
		return connect.NewResponse(&supervisorv1.PullImageResponse{
			Success: true,
			Message: fmt.Sprintf("Successfully pulled latest image for pool %s", p.Name),
		}), nil
	}

	go func() {
		_ = s.executePull(context.Background(), poolID, p.Name, image)
	}()

	return connect.NewResponse(&supervisorv1.PullImageResponse{
		Success: true,
		Message: fmt.Sprintf("Image pull initiated in background for pool %s", p.Name),
	}), nil
}

// startPull records a running pull, unless the pool already has one.
func (s *ImageUpdateService) startPull(poolID int64, image string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, running := s.pulls[poolID]; running {
		return false
	}
	run := runningPull{
		image:        image,
		startedAt:    time.Now().UTC().Format(time.RFC3339),
		pulledBefore: s.pulled[imageKey(image)],
	}
	if up, ok := s.updates[poolID]; ok && up.CurrentImage == image {
		run.id, run.digest = up.Id, up.LatestDigest
		// A retry drops the previous failure.
		up.Status, up.Error = imageStatusAvailable, ""
	} else {
		delete(s.updates, poolID)
		run.id = s.nextID
		s.nextID++
	}
	run.mark = s.nextID
	s.pulls[poolID] = run
	return true
}

func (s *ImageUpdateService) executePull(ctx context.Context, poolID int64, poolName, image string) error {
	pullCtx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()

	var pullErr error
	if s.puller != nil {
		pullErr = s.puller.PullImage(pullCtx, image)
	}

	var localDigest string
	if pullErr == nil && s.inspector != nil {
		localDigest, _ = s.inspector.GetLocalImageDigest(pullCtx, image)
	}

	if s.logger != nil {
		if pullErr != nil {
			s.logger.Error("background image pull failed", "pool", poolName, "image", image,
				"err", redact.WithURLs(pullErr.Error()))
		} else {
			s.logger.Info("image pull completed", "pool", poolName, "image", image)
		}
	}

	s.finishPull(poolID, localDigest, pullErr)
	if s.onPullComplete != nil {
		s.onPullComplete(poolID, pullErr)
	}
	return pullErr
}

// finishPull turns a running pull into its stored result. A success also
// settles what other pools hold about the same image.
func (s *ImageUpdateService) finishPull(poolID int64, localDigest string, pullErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	run := s.pulls[poolID]
	delete(s.pulls, poolID)
	up, flagged := s.updates[poolID]

	key := imageKey(run.image)

	// A notification recorded while the pull ran (a concurrent
	// CheckImageUpdate or FlagUpdate) for a digest this pull did not fetch
	// must survive a successful pull (RUN-158): deleting it made
	// DismissImageUpdate return NotFound and dropped the fresh notification.
	fetched := func(up *supervisorv1.ImageUpdate) bool {
		// One that announces no digest, such as the failed result of a pull
		// started without a notification, cannot be newer than what was
		// fetched.
		return up.Id < run.mark || up.LatestDigest == "" || up.LatestDigest == run.digest ||
			(localDigest != "" && up.LatestDigest == localDigest)
	}

	// Another pool may have pulled the same image while this pull failed:
	// the host has it, so there is no failure to report.
	if pullErr != nil && s.pulled[key] == run.pulledBefore {
		s.store(poolID, run, imageStatusFailed, pullErrorMessage(run.image, pullErr))
		return
	}
	if pullErr == nil {
		s.pulled[key]++
		for otherID, other := range s.updates {
			if otherID != poolID && imageKey(other.CurrentImage) == key && fetched(other) {
				other.Status, other.Error = imageStatusPulled, ""
			}
		}
	}
	if !flagged || fetched(up) {
		s.store(poolID, run, imageStatusPulled, "")
	}
}

// store records how a pool's pull ended. The caller holds s.mu.
func (s *ImageUpdateService) store(poolID int64, run runningPull, status, errText string) {
	up, ok := s.updates[poolID]
	if !ok {
		up = &supervisorv1.ImageUpdate{
			Id:           run.id,
			PoolId:       poolID,
			CurrentImage: run.image,
			LatestDigest: run.digest,
		}
		s.updates[poolID] = up
	}
	up.Status, up.Error = status, errText
	up.CheckedAt = time.Now().UTC().Format(time.RFC3339)
}

// ListImageUpdates lists pending image updates across pools.
func (s *ImageUpdateService) ListImageUpdates(_ context.Context, req *connect.Request[supervisorv1.ListImageUpdatesRequest]) (*connect.Response[supervisorv1.ListImageUpdatesResponse], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	poolID := req.Msg.PoolId
	ids := make(map[int64]struct{}, len(s.updates)+len(s.pulls))
	for pid := range s.updates {
		ids[pid] = struct{}{}
	}
	for pid := range s.pulls {
		ids[pid] = struct{}{}
	}

	res := make([]*supervisorv1.ImageUpdate, 0, len(ids))
	for _, pid := range slices.Sorted(maps.Keys(ids)) {
		if poolID > 0 && pid != poolID {
			continue
		}
		res = append(res, s.view(pid))
	}

	return connect.NewResponse(&supervisorv1.ListImageUpdatesResponse{
		Updates: res,
	}), nil
}

// DismissImageUpdate acknowledges and dismisses an image update notification.
func (s *ImageUpdateService) DismissImageUpdate(ctx context.Context, req *connect.Request[supervisorv1.DismissImageUpdateRequest]) (*connect.Response[supervisorv1.DismissImageUpdateResponse], error) {
	updateID := req.Msg.Id
	if updateID <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid update id is required"))
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	found := false
	for pid, up := range s.updates {
		if up.Id == updateID {
			delete(s.updates, pid)
			found = true
			break
		}
	}

	if !found {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("image update notification %d not found", updateID))
	}

	recordAuditLog(ctx, s.db, "image.dismiss_update", "image_update", &updateID, map[string]any{
		"notification_id": updateID,
	})

	return connect.NewResponse(&supervisorv1.DismissImageUpdateResponse{
		Success: true,
	}), nil
}
