package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buildkite/agent-stack-k8s/v2/api"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/config"
	"github.com/buildkite/agent/v4/agent"
	"github.com/buildkite/roko"

	"github.com/google/uuid"
	"github.com/jedib0t/go-pretty/v6/list"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

type podWatcher struct {
	logger      *slog.Logger
	k8s         kubernetes.Interface
	agentClient *api.AgentClient
	cfg         *config.Config

	// ImagePullBackOff detection waits at least this duration after pod
	// creation before it cancels the job.
	imagePullBackOffGracePeriod time.Duration

	// podPendingTimeout waits this duration for a pod that has entered
	// pending state before it will cancel the job
	podPendingTimeout time.Duration

	// Jobs that we've failed, cancelled, or were found to be in a terminal
	// state.
	ignoredJobsMu sync.RWMutex
	ignoredJobs   map[uuid.UUID]struct{}

	// Pods being watched for image-related failures (ImagePullBackOff,
	// ErrImageNeverPull, etc)
	watchingForImageFailureMu sync.Mutex
	watchingForImageFailure   map[uuid.UUID]*corev1.Pod

	// Jobs we've already sent an image-pull-failure stack notification for.
	// When an agent already owns the job we can't fail it ourselves, so we
	// surface the reason as a notification instead - but only once, to avoid
	// repeating it on every informer re-sync while the agent times out.
	imageFailureNotifiedMu sync.Mutex
	imageFailureNotified   map[uuid.UUID]struct{}

	// Pods being watched for exceeding the pending timeout
	watchingForPendingTimeoutMu sync.Mutex
	watchingForPendingTimeout   map[uuid.UUID]*corev1.Pod

	// Buildkite job checker for handling job cancellation
	// There is an argument to be made that these should live outside the podWatcher.
	// But, since these are designed to work for Pending pods only, podWatcher largely impact how these work.
	// So we put them in podWatcher.
	batchBkJobChecker *BatchBuildkiteJobChecker

	// This is the context passed to RegisterInformer.
	// It's being stored here (grrrr!) because the k8s ResourceEventHandler
	// interface doesn't have context args. (Working around an interface in a
	// library outside of our control is a carve-out from the usual rule.)
	// The context is needed to ensure job cancel checkers are cleaned up.
	resourceEventHandlerCtx context.Context
}

// NewPodWatcher creates an informer that does various things with pods and
// Buildkite jobs:
//   - If an init container fails, the BK Agent REST API will be used to fail
//     the job (since an agent hasn't run yet).
//   - If a container stays in ImagePullBackOff or ErrImageNeverPull state for
//     too long, the BK Agent REST API will be used to fail the job and the pod
//     will be evicted.
//   - If a container stays in ImagePullBackOff or ErrImageNeverPull, and the
//     pod somehow got through all the init containers (including the image
//     checks...) the Agent container should eventually detect a "lost client"
//     and fail the job.
//   - If a pod is pending, every so often Buildkite will be checked to see if
//     the corresponding job has been cancelled so that the pod can be evicted
//     early.
func NewPodWatcher(logger *slog.Logger, k8s kubernetes.Interface, agentClient *api.AgentClient, cfg *config.Config, bkJobChecker *BatchBuildkiteJobChecker) *podWatcher {
	imagePullBackOffGracePeriod := cfg.ImagePullBackOffGracePeriod
	podPendingTimeout := cfg.PodPendingTimeout
	if imagePullBackOffGracePeriod <= 0 {
		imagePullBackOffGracePeriod = config.DefaultImagePullBackOffGracePeriod
	}
	if podPendingTimeout <= 0 {
		podPendingTimeout = config.DefaultPodPendingTimeout
	}

	pw := &podWatcher{
		logger:                      logger,
		k8s:                         k8s,
		agentClient:                 agentClient,
		cfg:                         cfg,
		imagePullBackOffGracePeriod: imagePullBackOffGracePeriod,
		podPendingTimeout:           podPendingTimeout,
		ignoredJobs:                 make(map[uuid.UUID]struct{}),
		watchingForImageFailure:     make(map[uuid.UUID]*corev1.Pod),
		imageFailureNotified:        make(map[uuid.UUID]struct{}),
		watchingForPendingTimeout:   make(map[uuid.UUID]*corev1.Pod),
	}
	pw.batchBkJobChecker = bkJobChecker
	podWatcherIgnoredJobsGaugeFunc = func() int {
		pw.ignoredJobsMu.RLock()
		defer pw.ignoredJobsMu.RUnlock()
		return len(pw.ignoredJobs)
	}
	watchingForImageFailureGaugeFunc = func() int {
		pw.watchingForImageFailureMu.Lock()
		defer pw.watchingForImageFailureMu.Unlock()
		return len(pw.watchingForImageFailure)
	}
	return pw
}

// Creates a Pods informer and registers the handler on it
func (w *podWatcher) RegisterInformer(ctx context.Context, factory informers.SharedInformerFactory) error {
	informer := factory.Core().V1().Pods().Informer()
	// Must be set before AddEventHandler: if the informer has already been
	// started, AddEventHandler replays cached Pods to the handler immediately,
	// on another goroutine. See note on field.
	w.resourceEventHandlerCtx = ctx
	if _, err := informer.AddEventHandler(w); err != nil {
		return err
	}
	go factory.Start(ctx.Done())
	go w.imageFailureChecker(ctx, w.logger)
	go w.pendingTimeoutChecker(ctx, w.logger)
	return nil
}

func (w *podWatcher) OnDelete(previousState any) {
	podWatcherOnDeleteEventCounter.Inc()

	pod, _ := previousState.(*corev1.Pod)
	if pod == nil {
		return
	}

	log := loggerForObject(w.logger, pod)
	jobUUID, err := jobUUIDForObject(pod)
	if err != nil {
		log.Error("Job UUID label missing or invalid for pod")
		return
	}

	// No need to continue watching for image-related failures or cancellation.
	w.stopWatchingForImageFailure(jobUUID)
	w.stopWatchingForPendingTimeout(jobUUID)
	w.stopCheckingBuildkiteJob(jobUUID)

	// The pod is gone, so we can stop ignoring it (if it comes back).
	w.unignoreJob(jobUUID)
}

func (w *podWatcher) OnAdd(currentState any, _ bool) {
	podWatcherOnAddEventCounter.Inc()

	pod, _ := currentState.(*corev1.Pod)
	if pod == nil {
		return
	}

	w.runChecks(w.resourceEventHandlerCtx, pod)
}

func (w *podWatcher) OnUpdate(_, currentState any) {
	podWatcherOnUpdateEventCounter.Inc()

	// The previous state of the objects is not needed to run checks.
	pod, _ := currentState.(*corev1.Pod)
	if pod == nil {
		return
	}
	w.runChecks(w.resourceEventHandlerCtx, pod)
}

func (w *podWatcher) runChecks(ctx context.Context, pod *corev1.Pod) {
	log := loggerForObject(w.logger, pod)
	jobUUID, err := jobUUIDForObject(pod)
	if err != nil {
		log.Error("Job UUID label missing or invalid for pod")
		return
	}

	// If it's no longer pending, stop the job cancel checker. If its neither
	// pending nor running, stop watching for image-related failures.
	// (This makes sense to do whether or not the job UUID is ignored.)
	switch pod.Status.Phase {
	case corev1.PodPending:
		// Continue watching for failures or cancellation, if already doing so.

	case corev1.PodRunning:
		// Running: the agent container has started or is about to start, and it
		//          can handle the cancellation and exit.
		w.stopCheckingBuildkiteJob(jobUUID)
		w.stopWatchingForPendingTimeout(jobUUID)

	default:
		// Succeeded, Failed: it's already over.
		// Unknown: probably shouldn't interfere.
		w.stopWatchingForImageFailure(jobUUID)
		w.stopCheckingBuildkiteJob(jobUUID)
		w.stopWatchingForPendingTimeout(jobUUID)
	}

	if w.isIgnored(jobUUID) {
		log.Debug("Job is currently ignored for podWatcher checks")
		return
	}

	// Check for an init container that failed for any reason.
	// (Note: users can define their own init containers through podSpec.)
	w.failOnInitContainerFailure(ctx, log, pod, jobUUID)

	// Check for Buildkite job cancellation while the pod is pending.
	// Check that the pod doesn't stay in ImagePullBackOff or ErrImageNeverPull
	// for too long.
	switch pod.Status.Phase {
	case corev1.PodPending:
		w.watchForImageFailure(jobUUID, pod)
		w.watchForPendingTimeout(jobUUID, pod)
		w.batchBkJobChecker.AddPod(jobUUID, pod.ObjectMeta)

	case corev1.PodRunning:
		w.watchForImageFailure(jobUUID, pod)
	}
}

// waitingReasonFail maps waiting.Reason to "should this fail the job immediately?"
// false: it's failing, but don't fail the job immediately (apply grace period),
// true: fail immediately.
//
// ### Where reasons come from
//
// waiting.Reason reflects the error string of the error returned by startContainer:
// https://github.com/kubernetes/kubernetes/blob/6c8e5e2d416b2e0aba1c7bb7016d4fc6e691b867/pkg/kubelet/kuberuntime/kuberuntime_container.go#L199
// This includes container creation errors listed here:
// https://github.com/kubernetes/kubernetes/blob/6c8e5e2d416b2e0aba1c7bb7016d4fc6e691b867/pkg/kubelet/kuberuntime/kuberuntime_container.go#L66-L77
// which are:
//
//   - CreateContainerConfigError - failed to create container config
//   - PreCreateHookError - failed to execute PreCreateHook
//   - CreateContainerError - failed to create container
//   - PreStartHookError - failed to execute PreStartHook
//   - PostStartHookError - failed to execute PostStartHook
//
// It may be worth digging into k8s some more to figure out which (if any)
// of the container creation errors can be made insta-fail.
//
// as well as image puller errors from the image manager:
// https://github.com/kubernetes/kubernetes/blob/6c8e5e2d416b2e0aba1c7bb7016d4fc6e691b867/pkg/kubelet/images/image_manager.go#L164
// listed here:
// https://github.com/kubernetes/kubernetes/blob/6c8e5e2d416b2e0aba1c7bb7016d4fc6e691b867/pkg/kubelet/images/types.go#L27-L42
// These are:
//
//   - ImagePullBackOff - Container image pull failed, kubelet is backing off image pull
//   - ImageInspectError - Unable to inspect image
//   - ErrImagePull - General image pull error
//   - ErrImageNeverPull - Required Image is absent on host and PullPolicy is NeverPullImage
//   - InvalidImageName - Unable to parse the image name.
//
// re ErrImageNeverPull: in theory some process other than k8s itself
// could make the image available locally within the grace period, so we
// shouldn't necessarily insta-fail.
var waitingReasonFail = map[string]bool{
	"CreateContainerError":       false,
	"CreateContainerConfigError": false,
	"PreCreateHookError":         false,
	"PreStartHookError":          false,
	"ErrImageNeverPull":          false,
	"ErrImagePull":               false,
	"ImagePullBackOff":           false,
	"ImageInspectError":          false,
	"InvalidImageName":           true, // if it's invalid it can't ever be pulled
}

// podHasFailingImages returns a slice of container statuses when a pod has
// a container in an image-related failing state (ImagePullBackOff,
// ErrImageNeverPull, etc) for too long. If the slice is empty or nil, the pod
// is not failing (yet).
func (w *podWatcher) podHasFailingImages(log *slog.Logger, pod *corev1.Pod) []corev1.ContainerStatus {
	failImmediately := false // becomes true for InvalidImageName

	var statuses []corev1.ContainerStatus

	// If any init container fails to pull, whether it's one we added
	// specifically to check for pull failure, the pod won't run.
	for _, containerStatus := range pod.Status.InitContainerStatuses {
		waiting := containerStatus.State.Waiting
		if waiting == nil {
			continue
		}

		if instafail, failing := waitingReasonFail[waiting.Reason]; failing {
			statuses = append(statuses, containerStatus)
			failImmediately = failImmediately || instafail
		}
	}

	// These containers only run after the init containers have run.
	// Theoretically image failures could still happen even if all the init containers
	// successfully pulled. Container create errors are more likely.
	for _, containerStatus := range pod.Status.ContainerStatuses {
		waiting := containerStatus.State.Waiting
		if waiting == nil {
			continue
		}

		if instafail, failing := waitingReasonFail[waiting.Reason]; failing {
			if !instafail && !isSystemContainer(&containerStatus) {
				log.Info("Ignoring sidecar or other container while watching for failing statuses", "name", containerStatus.Name, "reason", waiting.Reason)
				continue
			}
			statuses = append(statuses, containerStatus)
			failImmediately = failImmediately || instafail
		}
	}

	if len(statuses) == 0 {
		// All's well with the world.
		return nil
	}

	if failImmediately {
		return statuses
	}

	// Apply the grace period
	if pod.Status.StartTime == nil {
		// Status could be unpopulated, or it hasn't started yet.
		return nil
	}
	startedAt := pod.Status.StartTime.Time
	if startedAt.IsZero() || time.Since(startedAt) < w.imagePullBackOffGracePeriod {
		// Not started yet, or started recently
		return nil
	}

	return statuses
}

// failOnInitContainerFailure looks for init containers that failed, and fails
// the job on Buildkite.
func (w *podWatcher) failOnInitContainerFailure(ctx context.Context, log *slog.Logger, pod *corev1.Pod, jobUUID uuid.UUID) {
	log.Debug("Checking pod for failed init containers")

	containerFails := make(map[string]*corev1.ContainerStateTerminated)
	var lastFailExitCode int32

	// If any init container fails, whether it's one we added specifically to
	// check for pull failure or not, the pod won't run.
	// However, native sidecar containers (init containers with RestartPolicy:
	// Always) run alongside main containers and are expected to terminate with
	// non-zero exit codes (e.g. SIGKILL/SIGTERM) during normal pod shutdown.
	for _, containerStatus := range pod.Status.InitContainerStatuses {
		term := containerStatus.State.Terminated
		if term == nil || term.ExitCode == 0 { // not terminated, or succeeded
			continue
		}
		if isSidecarInitContainer(pod, containerStatus.Name) {
			continue
		}
		containerFails[containerStatus.Name] = term
		lastFailExitCode = term.ExitCode
	}

	if len(containerFails) == 0 {
		// All's well with the world.
		return
	}

	// Attempt to acquire it and fail it ourselves.
	// Don't bother checking the current BK state of the job in advance, since
	// it should always be api.JobStatesScheduled. Init containers must all
	// succeed before the agent container starts.
	// If it's not in Scheduled state, acquire will fail, but also that would
	// imply something weird is going on with the job (another agent?) and we
	// probably shouldn't interfere.
	log.Info("One or more init containers failed. Failing.")
	message := w.formatInitContainerFails(containerFails)
	failureInfo := FailureInfo{
		Message:  message,
		ExitCode: lastFailExitCode,
		Reason:   agent.SignalReasonStackError,
	}
	if err := failForK8sObject(ctx, log, pod, failureInfo, w.agentClient); err != nil {
		log.Error("Could not fail Buildkite job", "error", err)
		podWatcherBuildkiteJobFailErrorsCounter.Inc()

		// If the error is permanent (e.g. 404 - job no longer exists on
		// Buildkite), ignore the job to prevent infinite retry on every
		// informer re-sync.
		if api.IsPermanentError(err) {
			w.ignoreJob(jobUUID)
			// We could do a pod cleanup here but it would be unnecessary.
			// We expect k8s pod to enter the Failed state, subsequently k8s Job will enter the Failed state too.
			// And then k8s will clean up the job/pod.
		}
		return
	}
	podWatcherBuildkiteJobFailsCounter.Inc()
	// No need to fall back to cancelling if acquire failed - see above.
	// No need to evict, the pod should be considered failed already.
}

func (w *podWatcher) formatInitContainerFails(terms map[string]*corev1.ContainerStateTerminated) string {
	keys := make([]string, 0, len(terms))
	for k := range terms {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	lw := list.NewWriter()
	for _, key := range keys {
		term := terms[key]
		lw.AppendItem(fmt.Sprintf("%s: exit code %d, signal %d, reason %s", key, term.ExitCode, term.Signal, term.Reason))
		appendMessageItem(lw, term.Message)
	}
	return "The following init containers failed:\n\n" + lw.Render()
}

func (w *podWatcher) formatImagePullFailureMessage(statuses []corev1.ContainerStatus) string {
	slices.SortFunc(statuses, func(a, b corev1.ContainerStatus) int {
		return cmp.Compare(a.Name, b.Name)
	})

	lw := list.NewWriter()
	for _, status := range statuses {
		// So far this function is only used for Waiting statuses.
		// The image ref may be malformed, hence quoting.
		lw.AppendItem(fmt.Sprintf("%s: %s, image %s", status.Name, status.State.Waiting.Reason, strconv.Quote(status.Image)))
		appendMessageItem(lw, status.State.Waiting.Message)
	}
	return "The following containers could not be created or their images could not be pulled:\n\n" + lw.Render()
}

// appendMessageItem adds msg as an indented item under the last item, if msg
// is not empty.
func appendMessageItem(lw list.Writer, msg string) {
	if msg == "" {
		return
	}
	lw.Indent()
	lw.AppendItem(msg)
	lw.UnIndent()
}

// formatImagePullFailureNotification produces a compact, single-line summary of
// image pull failures for a stack notification. Notifications have a small
// length limit (the full list goes to the job log via FailJob instead), so
// this keeps to "container: Reason (message)" per failing container.
func formatImagePullFailureNotification(statuses []corev1.ContainerStatus) string {
	slices.SortFunc(statuses, func(a, b corev1.ContainerStatus) int {
		return cmp.Compare(a.Name, b.Name)
	})

	parts := make([]string, 0, len(statuses))
	for _, status := range statuses {
		waiting := status.State.Waiting
		part := fmt.Sprintf("%s: %s", status.Name, waiting.Reason)
		if waiting.Message != "" {
			part += " (" + waiting.Message + ")"
		}
		parts = append(parts, part)
	}
	return "Image pull failure; the job will fail once the agent times out. " + strings.Join(parts, "; ")
}

func (w *podWatcher) stopCheckingBuildkiteJob(jobUUID uuid.UUID) {
	w.batchBkJobChecker.StopCheckingJob(jobUUID)
}

func forcefullyDeletePod(
	ctx context.Context,
	log *slog.Logger,
	k8s kubernetes.Interface,
	podMetadata *metav1.ObjectMeta,
	reason string,
) error {
	// Force immediate deletion with zero grace period
	// We generally believe when our controller decide a payload should go, there shouldn't be good reason to keep it waiting for
	// graceful timeout.
	//
	// Some organizations conduct massive job cancelling, without this, it will cause unnecessary cluster resource saturation.
	deleteOptions := metav1.DeleteOptions{
		GracePeriodSeconds: new(int64), // zero value
	}

	if err := k8s.CoreV1().Pods(podMetadata.Namespace).Delete(ctx, podMetadata.Name, deleteOptions); err != nil {
		// Another cleanup path may have already removed the pod. Its absence
		// satisfies the deletion request and must not keep cancellation alive.
		if kerrors.IsNotFound(err) {
			return nil
		}
		log.Error("Couldn't forcefully delete pod", "error", err)
		forcefulPodDeletionErrorsCounter.WithLabelValues(reason, string(kerrors.ReasonForError(err))).Inc()
		return err
	}
	forcefullyDeletedPodCounter.WithLabelValues(reason).Inc()

	return nil
}

// forcefullyDeleteJob deletes a k8s Job and, with Background propagation, any
// pods it owns. Used when a Buildkite job is cancelled before its k8s Job ever
// produced a pod, so there is nothing for forcefullyDeletePod to act on.
func forcefullyDeleteJob(
	ctx context.Context,
	log *slog.Logger,
	k8s kubernetes.Interface,
	jobMetadata *metav1.ObjectMeta,
	reason string,
) error {
	deleteOptions := metav1.DeleteOptions{
		GracePeriodSeconds: new(int64), // zero value
		// Without this the pods are orphaned rather than removed, which is the
		// opposite of the intent: the point is to stop the job consuming
		// cluster resources.
		PropagationPolicy: ptr.To(metav1.DeletePropagationBackground),
	}

	if err := k8s.BatchV1().Jobs(jobMetadata.Namespace).Delete(ctx, jobMetadata.Name, deleteOptions); err != nil {
		// A delayed delete event must not turn an already-deleted Job into an
		// endless cancellation retry loop.
		if kerrors.IsNotFound(err) {
			return nil
		}
		log.Error("Couldn't forcefully delete job", "error", err)
		forcefulJobDeletionErrorsCounter.WithLabelValues(reason, string(kerrors.ReasonForError(err))).Inc()
		return err
	}
	forcefullyDeletedJobCounter.WithLabelValues(reason).Inc()

	return nil
}

// imageFailureChecker is a goroutine that periodically checks pending and
// running pods for container statuses such as ImagePullBackOff,
// ErrImageNeverPull, etc.
func (w *podWatcher) imageFailureChecker(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			// continue below
		}

		var failingPods []failingPod

		// Move failing pods from pendingPods to failingPods.
		w.watchingForImageFailureMu.Lock()
		for jobUUID, pod := range w.watchingForImageFailure {
			statuses := w.podHasFailingImages(log, pod)
			log.Debug(
				"checking pod for image failure",
				"pod_name", pod.Name,
				"len(statuses)", len(statuses),
			)
			if len(statuses) == 0 {
				continue
			}
			failingPods = append(failingPods, failingPod{jobUUID: jobUUID, pod: pod, statuses: statuses})
			delete(w.watchingForImageFailure, jobUUID)
		}
		w.watchingForImageFailureMu.Unlock()

		// Fail/cancel the corresponding jobs on Buildkite, and evict the
		// pods.
		for _, fp := range failingPods {
			w.failForImageFailure(ctx, log, fp)
		}
	}
}

// pendingTimeoutChecker is a goroutine that periodically checks pending pods
// to see if they have exceeded the pending timeout.
func (w *podWatcher) pendingTimeoutChecker(ctx context.Context, log *slog.Logger) {
	ticker := time.Tick(time.Second)

	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker:
			// continue below
		}

		var timedOutPods []*corev1.Pod

		// Check all pending pods for timeout.
		w.watchingForPendingTimeoutMu.Lock()
		for jobUUID, pod := range w.watchingForPendingTimeout {
			if w.podHasExceededPendingTimeout(log, pod) {
				log.Debug(
					"pod has exceeded pending timeout",
					"pod_name", pod.Name,
				)
				timedOutPods = append(timedOutPods, pod)
				delete(w.watchingForPendingTimeout, jobUUID)
			}
		}
		w.watchingForPendingTimeoutMu.Unlock()

		// Fail the corresponding jobs on Buildkite and delete the pods.
		for _, pod := range timedOutPods {
			w.failForPendingTimeout(ctx, log, pod)
		}
	}
}

// podHasExceededPendingTimeout checks if a pod has been in Pending state for
// longer than the configured timeout. It excludes pods that are already being
// handled by the image failure checker (ImagePullBackOff, ErrImageNeverPull, etc).
func (w *podWatcher) podHasExceededPendingTimeout(log *slog.Logger, pod *corev1.Pod) bool {
	// Only check pods that are actually in Pending state
	if pod.Status.Phase != corev1.PodPending {
		return false
	}

	// Exclude pods that are already being handled by image failure checker
	// Check init containers for image-related failures
	for _, containerStatus := range pod.Status.InitContainerStatuses {
		waiting := containerStatus.State.Waiting
		if waiting == nil {
			continue
		}
		if _, imgFailChecker := waitingReasonFail[waiting.Reason]; imgFailChecker {
			// This pod is already being handled by the image failure checker
			log.Debug("Excluding pod from pending timeout check due to image failure", "reason", waiting.Reason)
			return false
		}
	}

	// Check regular containers for image-related failures
	for _, containerStatus := range pod.Status.ContainerStatuses {
		waiting := containerStatus.State.Waiting
		if waiting == nil {
			continue
		}
		if _, imgFailChecker := waitingReasonFail[waiting.Reason]; imgFailChecker {
			// This pod is already being handled by the image failure checker
			log.Debug("Excluding pod from pending timeout check due to image failure", "reason", waiting.Reason)
			return false
		}
	}

	// Check if the pod has exceeded the timeout
	// Use CreationTimestamp instead of StartTime because StartTime is only set
	// when a pod is assigned to a node. For pods that can't be scheduled
	// (e.g., node selector mismatch, insufficient resources), StartTime remains nil.
	createdAt := pod.CreationTimestamp.Time
	return time.Since(createdAt) >= w.podPendingTimeout
}

// failForPendingTimeout fails the job on Buildkite and deletes the pod.
func (w *podWatcher) failForPendingTimeout(ctx context.Context, log *slog.Logger, pod *corev1.Pod) {
	log = loggerForObject(log, pod)
	jobUUID, err := jobUUIDForObject(pod)
	if err != nil {
		log.Error("Could not find Job UUID from pod metadata", "error", err)
		return
	}

	log.Info("Pod has been pending too long. Failing job.")

	// Create the failure message
	pendingDuration := time.Since(pod.CreationTimestamp.Time)
	var message strings.Builder
	fmt.Fprintf(&message, "The pod has been in Pending state for %s without starting.\n", pendingDuration.Round(time.Second))

	// Add pod conditions to help diagnose the issue
	if len(pod.Status.Conditions) > 0 {
		message.WriteString("\nPod Conditions:\n")
		for _, condition := range pod.Status.Conditions {
			fmt.Fprintf(&message, "  - %s: %s (Reason: %s, Message: %s)\n",
				condition.Type, condition.Status, condition.Reason, condition.Message)
		}
	}

	failureInfo := FailureInfo{
		Message: message.String(),
		Reason:  agent.SignalReasonStackError,
	}

	// Fail the job on Buildkite
	if err := failForK8sObject(ctx, log, pod, failureInfo, w.agentClient); err != nil {
		log.Error("Could not fail Buildkite job", "error", err)
		podWatcherBuildkiteJobFailErrorsCounter.Inc()

		// If the error is permanent, ignore the job to prevent infinite retry
		if api.IsPermanentError(err) {
			w.ignoreJob(jobUUID)
		}
		return
	}
	podWatcherBuildkiteJobFailsCounter.Inc()

	// Delete the pod
	if err := forcefullyDeletePod(ctx, log, w.k8s, &pod.ObjectMeta, "pending_timeout"); err != nil {
		return
	}

	// Mark the job as ignored to avoid further processing
	w.ignoreJob(jobUUID)
}

// failingPod captures information about a pending or running pod that is now
// failing.
type failingPod struct {
	jobUUID  uuid.UUID
	pod      *corev1.Pod
	statuses []corev1.ContainerStatus
}

// failForImageFailure fails or cancels the corresponding job on Buildkite, and
// evicts the pod as needed.
func (w *podWatcher) failForImageFailure(ctx context.Context, log *slog.Logger, failingPod failingPod) {
	jobUUID := failingPod.jobUUID
	pod := failingPod.pod
	statuses := failingPod.statuses

	// Get the current job state from BK.
	// What we do next depends on what state it is in.
	retrier := roko.NewRetrier(
		roko.WithStrategy(roko.ExponentialSubsecond(1*time.Second)),
		roko.WithJitterRange(-1*time.Second, 1*time.Second),
		roko.WithMaxAttempts(5),
	)
	job, err := roko.DoFunc(ctx, retrier, func(*roko.Retrier) (*api.AgentJobState, error) {
		job, retryAfter, err := w.agentClient.GetJobState(ctx, jobUUID.String())
		if api.IsPermanentError(err) {
			retrier.Break()
		}
		retrier.SetNextInterval(max(retryAfter, retrier.NextInterval()))
		return job, err
	})
	if err != nil {
		log.Warn("Failed to fetch state of job", "error", err)
		return
	}
	log = log.With("job_state", string(job.State))

	switch job.State {
	case api.JobStateScheduled, api.JobStateReserved:
		// We can acquire it and fail it ourselves.
		// Note with the reserved state, we are assuming that the current stack runtime would be the reservation owner.
		log.Info("One or more job containers are waiting too long to create or for images to pull. Failing.")
		message := w.formatImagePullFailureMessage(statuses)
		failureInfo := FailureInfo{
			Message: message,
			// Do we have a better status code to report here?
		}
		if err := failForK8sObject(ctx, log, pod, failureInfo, w.agentClient); err != nil {
			podWatcherBuildkiteJobFailErrorsCounter.Inc()
			// Maybe the job was acquired by an agent in the meantime?
			// Maybe the job was cancelled in the meantime?
			// Either way we've done what we can here.
			log.Error("Could not fail Buildkite job", "error", err)
			return
		}
		podWatcherBuildkiteJobFailsCounter.Inc()
		// Also delete the pod, because it won't die on its own.

		if err := forcefullyDeletePod(ctx, log, w.k8s, &pod.ObjectMeta, "image_pull_failure"); err != nil {
			// K8s API overloaded? rate limit? -> TODO in this case we should retry
			// Admission controller blocks this?
			// Insufficient RBAC permission?
			// K8s node goes down?
			// In these case, we've done what we can.
			return
		}

		// Mark the job as ignored to avoid further processing
		jobUUID, err := jobUUIDForObject(&pod.ObjectMeta)
		if err != nil {
			log.Error("Could find Job UUID from pod metadata", "error", err)
			return
		}
		w.ignoreJob(jobUUID)

	case api.JobStateAccepted, api.JobStateAssigned, api.JobStateRunning:
		if w.deleteIfAgentNeverStarted(ctx, log, jobUUID, pod) {
			return
		}
		// An agent is already doing something with the job, so we let it fail
		// rather than acquiring it ourselves. But the agent can't see why a
		// sibling container won't start - it only reports a generic
		// container-start timeout. Surface the image pull failure as a stack
		// notification so the reason shows up in the build UI. Send it once
		// per job to avoid repeating on every re-sync.
		log.Debug("Job is the responsibility of an agent; surfacing image pull failure as a notification")
		if w.markImageFailureNotified(jobUUID) {
			w.agentClient.CreateStackNotification(ctx, jobUUID.String(), formatImagePullFailureNotification(statuses))
		}

	case api.JobStateCanceling, api.JobStateCanceled, api.JobStateFinished, api.JobStateSkipped:
		// If the job is in one of these states, we can neither acquire nor
		// cancel it (now or in the future).
		if w.deleteIfAgentNeverStarted(ctx, log, jobUUID, pod) {
			return
		}
		log.Debug("Job not acquirable or cancelable")
		w.ignoreJob(jobUUID)

	default:
		// Most states don't make sense for a command job that we've started
		// a pod for (e.g. blocked, broken, expired, pending, waiting, ...)
		// Maybe the meanings of states has changed since this build?
		// Log a message but don't do anything.
		log.Warn("Job not in actionable state")
	}
}

// deleteIfAgentNeverStarted deletes a failing pod whose agent container never
// started, once its Buildkite job is past Scheduled. The agent that owns the
// job is then somewhere else (another stack on the same queue, or another
// pod), or the job is over, so this pod can never run it. Nothing else would
// remove it: the pending timeout skips pods in these waiting states, and the
// cancel checker stops once the job leaves Scheduled. It would stay Pending
// until the Job's activeDeadlineSeconds. Scheduler sets BackoffLimit=0, so
// deleting the pod also ends the k8s Job.
func (w *podWatcher) deleteIfAgentNeverStarted(ctx context.Context, log *slog.Logger, jobUUID uuid.UUID, pod *corev1.Pod) bool {
	if !agentContainerNeverStarted(pod) {
		return false
	}
	log.Info("This pod's agent never started and the job is not runnable here. Deleting the pod.")
	if err := forcefullyDeletePod(ctx, log, w.k8s, &pod.ObjectMeta, "job_not_runnable_here"); err != nil {
		// Leave the job unignored: the pod is still there.
		return true
	}
	w.ignoreJob(jobUUID)
	return true
}

// agentContainerNeverStarted reports whether the pod's agent container is
// waiting and has never run. Job pods use restartPolicy: Never, so a waiting
// agent with no previous termination has never started.
func agentContainerNeverStarted(pod *corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != AgentContainerName {
			continue
		}
		return status.State.Waiting != nil &&
			status.LastTerminationState.Terminated == nil &&
			!ptr.Deref(status.Started, false)
	}
	return false
}

func (w *podWatcher) ignoreJob(jobUUID uuid.UUID) {
	w.ignoredJobsMu.Lock()
	defer w.ignoredJobsMu.Unlock()
	w.ignoredJobs[jobUUID] = struct{}{}
}

func (w *podWatcher) unignoreJob(jobUUID uuid.UUID) {
	w.ignoredJobsMu.Lock()
	defer w.ignoredJobsMu.Unlock()
	delete(w.ignoredJobs, jobUUID)
}

func (w *podWatcher) isIgnored(jobUUID uuid.UUID) bool {
	w.ignoredJobsMu.RLock()
	defer w.ignoredJobsMu.RUnlock()
	_, ignore := w.ignoredJobs[jobUUID]
	return ignore
}

func (w *podWatcher) watchForImageFailure(jobUUID uuid.UUID, pod *corev1.Pod) {
	w.watchingForImageFailureMu.Lock()
	defer w.watchingForImageFailureMu.Unlock()
	w.watchingForImageFailure[jobUUID] = pod
}

func (w *podWatcher) stopWatchingForImageFailure(jobUUID uuid.UUID) {
	w.watchingForImageFailureMu.Lock()
	delete(w.watchingForImageFailure, jobUUID)
	w.watchingForImageFailureMu.Unlock()

	// Once we stop watching (pod gone or terminal), forget that we notified so
	// a retried pod for the same job can notify again.
	w.imageFailureNotifiedMu.Lock()
	delete(w.imageFailureNotified, jobUUID)
	w.imageFailureNotifiedMu.Unlock()
}

// markImageFailureNotified records that an image-failure notification has been
// sent for the job. It returns true the first time (caller should send), false
// on subsequent calls.
func (w *podWatcher) markImageFailureNotified(jobUUID uuid.UUID) bool {
	w.imageFailureNotifiedMu.Lock()
	defer w.imageFailureNotifiedMu.Unlock()
	if _, done := w.imageFailureNotified[jobUUID]; done {
		return false
	}
	w.imageFailureNotified[jobUUID] = struct{}{}
	return true
}

func (w *podWatcher) watchForPendingTimeout(jobUUID uuid.UUID, pod *corev1.Pod) {
	w.watchingForPendingTimeoutMu.Lock()
	defer w.watchingForPendingTimeoutMu.Unlock()
	w.watchingForPendingTimeout[jobUUID] = pod
}

func (w *podWatcher) stopWatchingForPendingTimeout(jobUUID uuid.UUID) {
	w.watchingForPendingTimeoutMu.Lock()
	defer w.watchingForPendingTimeoutMu.Unlock()
	delete(w.watchingForPendingTimeout, jobUUID)
}

// isSidecarInitContainer reports whether the named init container is a native
// sidecar (has RestartPolicy set to Always). These containers run alongside
// main containers and should not be treated as gating init containers.
func isSidecarInitContainer(pod *corev1.Pod, name string) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == name {
			return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
		}
	}
	return false
}

// All container-\d containers will have the agent installed as their PID 1.
// Therefore, their lifecycle is well monitored in our backend, allowing us to terminate them if they fail to start.
//
// (The name "system container" is subject to more debate.)
func isSystemContainer(containerStatus *corev1.ContainerStatus) bool {
	name := containerStatus.Name
	if slices.Contains([]string{AgentContainerName, CopyAgentContainerName, CheckoutContainerName}, name) {
		return true
	}
	// This will arguably cause some false positives, but:
	//   1. The change is low.
	//   2. we plan replace this soon.
	matched, _ := regexp.MatchString(`container-\d+`, name)
	return matched
}
