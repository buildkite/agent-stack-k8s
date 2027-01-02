package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"strconv"
	"time"

	"github.com/buildkite/agent-stack-k8s/v2/api"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/agenttags"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/capacity"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/config"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/deduper"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/jatissuer"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/limiter"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/model"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/monitor"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/reserver"
	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/scheduler"
	"github.com/buildkite/stacksapi"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
)

const agentTokenKey = "BUILDKITE_AGENT_TOKEN"

func Run(ctx context.Context, logger *slog.Logger, k8sClient kubernetes.Interface, cfg *config.Config) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	httpMuxes := make(map[string]*http.ServeMux)

	if cfg.ProfilerAddress != "" {
		logger.Info("profiler listening for requests")
		// Specifically set the mux to DefaultServeMux, because the pprof
		// handlers are registered there.
		httpMuxes[cfg.ProfilerAddress] = http.DefaultServeMux
	}
	if cfg.PrometheusPort > 0 {
		logger.Info("prometheus metrics handler listening for requests")
		addr := ":" + strconv.Itoa(int(cfg.PrometheusPort))
		// If PrometheusAddress == ProfilerAddress, the mux will already be set
		// to DefaultServeMux.
		// If PrometheusAddress != ProfilerAddress, we don't want to
		// expose pprof handlers on this mux, so make a new mux.
		mux := httpMuxes[addr]
		if mux == nil {
			mux = http.NewServeMux()
		}
		mux.Handle("GET /metrics", promhttp.Handler())
		httpMuxes[addr] = mux
	}

	for addr, mux := range httpMuxes {
		go func() {
			svr := &http.Server{
				Addr:              addr,
				ReadHeaderTimeout: 2 * time.Second,
				Handler:           mux,
			}
			logger.Error("http server exited", "error", svr.ListenAndServe())
		}()
	}

	// Agent token required to query for jobs.
	agentToken, err := fetchAgentToken(ctx, logger, k8sClient, cfg.Namespace, cfg.AgentTokenSecret)
	if err != nil {
		logger.Error("Couldn't get agent token from secret", "error", err)
		return
	}

	agentEndpoint := ""
	if cfg.AgentConfig != nil && cfg.AgentConfig.Endpoint != nil {
		agentEndpoint = *cfg.AgentConfig.Endpoint
	}

	agentTags, tagErrs := agenttags.TagMapFromTags(cfg.Tags)
	if err := errors.Join(tagErrs...); err != nil {
		logger.Error("Couldn't process the configured agent tags", "error", err)
		return
	}

	queue := cmp.Or(cfg.Queue, agentTags["queue"])
	if queue == "" {
		logger.Info("Listening to the default queue for the given cluster. To listen to a specific queue, set the `queue` configuration option, or set the `queue` tag in the `tags` configuration option.")
		queue = stacksapi.DefaultQueue
	}

	agentTags["queue"] = queue

	agentTokenClient, err := api.NewAgentTokenClient(api.AgentTokenClientOpts{
		Token:           agentToken,
		Endpoint:        agentEndpoint,
		HTTPTimeout:     cfg.HTTPTimeout,
		Logger:          logger,
		LogHTTPPayloads: cfg.LogHTTPPayloads,
	})
	if err != nil {
		logger.Error("Couldn't create Agent token API client", "error", err)
		return
	}
	agentTokenIdentity, _, err := agentTokenClient.GetTokenIdentity(ctx)
	if err != nil {
		logger.Error("Couldn't get agent token identity", "error", err)
		return
	}

	if agentTokenIdentity.ClusterUUID == "" {
		logger.Error("Detected unclustered agent token, please upgrade to a cluster agent token: https://buildkite.com/organizations/~/clusters/~/tokens")
		return
	}

	logger.Info("Starting controller",
		"cluster-name", agentTokenIdentity.ClusterName,
		"organization-slug", agentTokenIdentity.OrganizationSlug,
		"agent-endpoint", agentEndpoint,
		"namespace", cfg.Namespace,
		"queue", queue,
		"stack-id", cfg.ID,
	)

	agentClient, err := api.NewAgentClient(ctx, api.AgentClientOpts{
		Token:           agentToken,
		Endpoint:        agentEndpoint,
		ClusterID:       agentTokenIdentity.ClusterUUID,
		Queue:           queue,
		StackID:         cfg.ID,
		AgentQueryRules: cfg.Tags,
		Logger:          logger,
		HTTPTimeout:     cfg.HTTPTimeout,
		LogHTTPPayloads: cfg.LogHTTPPayloads,
	})
	if err != nil {
		logger.Error("Couldn't create Agent API client", "error", err)
		return
	}

	if err := agentClient.Start(ctx); err != nil {
		logger.Error("Couldn't start Agent API client", "error", err)
		return
	}

	dispatchCtx, cancelDispatch := context.WithCancel(context.WithoutCancel(ctx))
	var dispatchLimiter *limiter.Limiter
	defer func() {
		// Also stop intake if startup or the monitor fails without a signal.
		stop()
		logger.Info("gracefully shutting down controller...")
		if dispatchLimiter != nil {
			// Leave room for deregistration within Kubernetes' default 30s
			// termination grace period. Do not wait for workloads to finish.
			drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			if err := dispatchLimiter.Drain(drainCtx); err != nil {
				logger.Warn("dispatch drain deadline reached; unfinished reservations may remain until expiry", "error", err)
			}
			cancel()
		}
		cancelDispatch()
		agentClient.Stop()
		deregisterCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Best effort: the backend also cleans up deregistration failures.
		if err := agentClient.DeregisterStack(deregisterCtx); err != nil {
			logger.Error("failed to deregister stack", "error", err)
		} else {
			logger.Info("deregistered stack")
		}
		logger.Info("controller exiting")
	}()

	// **************************************************************************
	// ***                        JOB FLOW                                    ***
	// ***  Monitor -> Limiter -> Reserver -> JAT issuer -> Deduper -> Scheduler  ***
	// **************************************************************************
	//
	// Monitor polls Buildkite for jobs. It passes them to Limiter.
	m, err := monitor.New(logger.With("component", "monitor"), agentClient, monitor.Config{
		Namespace:            cfg.Namespace,
		ClusterUUID:          agentTokenIdentity.ClusterUUID,
		Queue:                queue,
		MaxInFlight:          cfg.MaxInFlight,
		PollInterval:         cfg.PollInterval,
		Tags:                 cfg.Tags,
		TagMap:               agentTags,
		PaginationPageSize:   cfg.PaginationPageSize,
		PaginationDepthLimit: cfg.PaginationDepthLimit,
		QueryResetInterval:   cfg.QueryResetInterval,
	})
	if err != nil {
		logger.Error("failed to create monitor", "error", err)
		return
	}

	// Scheduler does the complicated work of converting a Buildkite job into
	// a pod to run that job. It talks to the k8s API to create pods.
	sched := scheduler.New(logger.With("component", "scheduler"), k8sClient, agentClient, scheduler.Config{
		Namespace:                            cfg.Namespace,
		ID:                                   cfg.ID,
		Image:                                cfg.Image,
		AgentTokenSecretName:                 cfg.AgentTokenSecret,
		EnableJobAcquisitionTokens:           cfg.EnableJobAcquisitionTokens,
		JobTTL:                               cfg.JobTTL,
		JobPrefix:                            cfg.JobPrefix,
		JobActiveDeadlineSeconds:             cfg.JobActiveDeadlineSeconds,
		DefaultTerminationGracePeriodSeconds: cfg.DefaultTerminationGracePeriodSeconds,
		AdditionalRedactedVars:               cfg.AdditionalRedactedVars,
		WorkspaceVolume:                      cfg.WorkspaceVolume,
		WorkspaceMountSubPathExpr:            cfg.WorkspaceMountSubPathExpr,
		AgentConfig:                          cfg.AgentConfig,
		DefaultCheckoutParams:                cfg.DefaultCheckoutParams,
		DefaultCommandParams:                 cfg.DefaultCommandParams,
		DefaultSidecarParams:                 cfg.DefaultSidecarParams,
		DefaultMetadata:                      cfg.DefaultMetadata,
		DefaultImagePullPolicy:               cfg.DefaultImagePullPolicy,
		DefaultImageCheckPullPolicy:          cfg.DefaultImageCheckPullPolicy,
		PodSpecPatch:                         cfg.PodSpecPatch,
		ProhibitK8sPlugin:                    cfg.ProhibitKubernetesPlugin,
		AllowPodSpecPatchUnsafeCmdMod:        cfg.AllowPodSpecPatchUnsafeCmdMod,
		SkipImageCheckContainers:             cfg.SkipImageCheckContainers,
		ImageCheckContainerCPULimit:          cfg.ImageCheckContainerCPULimit,
		ImageCheckContainerMemoryLimit:       cfg.ImageCheckContainerMemoryLimit,
		ResourceClasses:                      cfg.ResourceClasses,
		DefaultResourceClassName:             cfg.DefaultResourceClassName,
	})

	informerFactory, err := NewInformerFactory(k8sClient, cfg.Namespace, cfg.ID)
	if err != nil {
		logger.Error("failed to create informer", "error", err)
		return
	}

	// Deduper prevents multiple pods being scheduled for the same job.
	// It passes jobs to the final scheduler.
	deduper := deduper.New(logger.With("component", "deduper"), sched)
	if err := deduper.RegisterInformer(ctx, informerFactory); err != nil {
		logger.Error("failed to register deduper informer", "error", err)
		return
	}

	// Limiter prevents scheduling more than cfg.MaxInFlight jobs at once
	// (if configured) and is responsible for the priority queue of jobs.
	// Reserve only after acquiring a slot, so queued jobs remain available to
	// other stacks rather than waiting here with an exclusive reservation.
	var postLimiter model.JobHandler = deduper
	if cfg.EnableJobAcquisitionTokens {
		postLimiter = jatissuer.New(dispatchCtx, logger.With("component", "jat-issuer"), agentClient, deduper, cfg.ReservationExpirySeconds)
	}
	postLimiter = reserver.New(dispatchCtx, logger.With("component", "reserver"), agentClient, postLimiter, cfg.ReservationExpirySeconds)
	limiter := limiter.New(ctx, logger.With("component", "limiter"), postLimiter,
		cfg.MaxInFlight,
		cfg.JobCreationConcurrency,
		cfg.WorkQueueLimit,
	)
	dispatchLimiter = limiter
	if err := limiter.RegisterInformer(ctx, informerFactory); err != nil {
		logger.Error("failed to register limiter informer", "error", err)
		return
	}

	if cfg.CapacityGate != nil {
		gate, err := capacity.New(logger.With("component", "capacity-gate"), cfg.CapacityGate)
		if err != nil {
			logger.Error("failed to create capacity gate", "error", err)
			return
		}
		// Capacity is shared with pods outside this controller's namespace and
		// labels, so the gate watches the whole cluster.
		clusterFactory := informers.NewSharedInformerFactory(k8sClient, 0)
		if err := gate.Register(ctx, clusterFactory, limiter.Recheck); err != nil {
			logger.Error("failed to register capacity gate informers", "error", err)
			return
		}
		limiter.SetAdmitter(gate)
	}

	if cfg.EnableCompletionWatcher {
		// PodCompletionWatcher watches k8s for pods where the agent has terminated,
		// in order to clean up the pod. This is necessary for cleaning up unmanaged
		// containers added via podSpecPatch, and also provides backward compatibility
		// with legacy sidecars from older controller versions (pre-KEP-753).
		completions := scheduler.NewPodCompletionWatcher(logger.With("component", "completions"), k8sClient, cfg.DefaultTerminationGracePeriodSeconds)
		if err := completions.RegisterInformer(ctx, informerFactory); err != nil {
			logger.Error("failed to register completions informer", "error", err)
			return
		}
	}

	// The Buildkite job cancel checker is shared by both watchers. jobWatcher
	// registers k8s Jobs that have no pod, podWatcher registers pending pods,
	// and both use the same poll loop against the Buildkite API. Sharing it
	// keeps one registration per Buildkite job, so a job cannot be checked
	// twice or deleted by two paths at once.
	jobCancelCheckerInterval := cfg.JobCancelCheckerPollInterval
	if jobCancelCheckerInterval <= 0 {
		jobCancelCheckerInterval = config.DefaultJobCancelCheckerPollInterval
	}
	bkJobChecker := scheduler.NewBatchBuildkiteJobChecker(
		logger.With("component", "buildkiteJobChecker"),
		agentClient,
		k8sClient,
		jobCancelCheckerInterval,
	)

	// JobWatcher watches for jobs in bad conditions to clean up:
	// * Jobs that fail without ever creating a pod
	// * Jobs that stall forever without ever creating a pod
	// * Jobs with no pod whose Buildkite job has been cancelled
	jobWatcher := scheduler.NewJobWatcher(
		logger.With("component", "jobWatcher"),
		k8sClient,
		agentClient,
		cfg,
		bkJobChecker,
	)
	if err := jobWatcher.RegisterInformer(ctx, informerFactory); err != nil {
		logger.Error("failed to register jobWatcher informer", "error", err)
		return
	}

	// PodWatcher watches for other conditions to clean up pods:
	// * Pods where an init container failed for any reason
	// * Pods where a container is in ImagePullBackOff for too long
	// * Pods that are still pending, but the Buildkite job has been cancelled
	podWatcher := scheduler.NewPodWatcher(
		logger.With("component", "podWatcher"),
		k8sClient,
		agentClient,
		cfg,
		bkJobChecker,
	)
	if err := podWatcher.RegisterInformer(ctx, informerFactory); err != nil {
		logger.Error("failed to register podWatcher informer", "error", err)
		return
	}
	bkJobChecker.StartChecking(ctx)

	select {
	case <-ctx.Done():
	case err := <-m.Start(ctx, limiter):
		logger.Error("monitor failed", "error", err)
	}
}

// NewInformerFactory returns an informer factory configured to watch resources
// (pods, jobs) created by the scheduler. It matches pods that are labeled with
// a job uuid and the agent tags that the scheduler was configured with.
func NewInformerFactory(
	k8s kubernetes.Interface,
	namespace string,
	id string,
) (informers.SharedInformerFactory, error) {
	requirements := make(labels.Requirements, 0)
	hasUUID, err := labels.NewRequirement(config.UUIDLabel, selection.Exists, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build uuid label selector for job manager: %w", err)
	}
	requirements = append(requirements, *hasUUID)

	if id != "" {
		hasRightID, err := labels.NewRequirement(config.ControllerIDLabel, selection.Equals, []string{id})
		if err != nil {
			return nil, fmt.Errorf("failed to build controller id label selector for job manager: %w", err)
		}
		requirements = append(requirements, *hasRightID)
	} else {
		// In the case when ID isn't specified, we shouldn't try to monitor those jobs that has ID label.
		// Note that ID is set by the Helm chart, so this should not happen in usual installations.
		noID, err := labels.NewRequirement(config.ControllerIDLabel, selection.DoesNotExist, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to build controller id label selector for job manager: %w", err)
		}
		requirements = append(requirements, *noID)
	}

	return informers.NewSharedInformerFactoryWithOptions(
		k8s,
		0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(opt *metav1.ListOptions) {
			opt.LabelSelector = labels.NewSelector().Add(requirements...).String()
		}),
		informers.WithTransform(informerTransform),
	), nil
}

// informerTransform strips unused fields from objects prior to caching.
// Per the informer docs, this needs to be fast and idempotent.
func informerTransform(obj any) (any, error) {
	switch obj := obj.(type) {
	case *corev1.Pod:
		// Pod metadata we care about:
		// - Name
		// - Labels
		// Pod metadata we don't care about:
		obj.DeletionTimestamp = nil
		obj.DeletionGracePeriodSeconds = nil
		obj.Annotations = nil
		obj.OwnerReferences = nil
		obj.Finalizers = nil
		obj.ManagedFields = nil

		// Pod spec fields we care about (after creation) include:
		// - InitContainers[...].RestartPolicy
		// - (maybe) TerminationGracePeriodSeconds
		// - (maybe) ActiveDeadlineSeconds
		// Various pod spec fields we don't care about (after creation):
		obj.Spec.Volumes = nil
		obj.Spec.Containers = nil
		obj.Spec.EphemeralContainers = nil
		obj.Spec.RestartPolicy = ""
		obj.Spec.DNSPolicy = ""
		obj.Spec.NodeSelector = nil
		obj.Spec.ServiceAccountName = ""
		obj.Spec.DeprecatedServiceAccount = ""
		obj.Spec.AutomountServiceAccountToken = nil
		obj.Spec.NodeName = ""
		obj.Spec.ShareProcessNamespace = nil
		obj.Spec.SecurityContext = nil
		obj.Spec.ImagePullSecrets = nil
		obj.Spec.Hostname = ""
		obj.Spec.Subdomain = ""
		obj.Spec.Affinity = nil
		obj.Spec.SchedulerName = ""
		obj.Spec.Tolerations = nil
		obj.Spec.HostAliases = nil
		obj.Spec.PriorityClassName = ""
		obj.Spec.Priority = nil
		obj.Spec.DNSConfig = nil
		obj.Spec.ReadinessGates = nil
		obj.Spec.RuntimeClassName = nil
		obj.Spec.EnableServiceLinks = nil
		obj.Spec.PreemptionPolicy = nil
		obj.Spec.Overhead = nil
		obj.Spec.TopologySpreadConstraints = nil
		obj.Spec.SetHostnameAsFQDN = nil
		obj.Spec.OS = nil
		obj.Spec.HostUsers = nil
		obj.Spec.SchedulingGates = nil
		obj.Spec.ResourceClaims = nil
		obj.Spec.Resources = nil
		obj.Spec.HostnameOverride = nil

		// Pod status fields we care about include:
		// - Phase
		// - ContainerStatuses
		// Various pod status fields we don't care about:
		obj.Status.NominatedNodeName = ""
		obj.Status.HostIP = ""
		obj.Status.HostIPs = nil
		obj.Status.PodIP = ""
		obj.Status.PodIPs = nil
		obj.Status.QOSClass = ""
		obj.Status.EphemeralContainerStatuses = nil
		obj.Status.Resize = ""
		obj.Status.ResourceClaimStatuses = nil
		obj.Status.ExtendedResourceClaimStatus = nil
		obj.Status.AllocatedResources = nil
		obj.Status.Resources = nil
		return obj, nil

	case *batchv1.Job:
		jobAcquisitionTokenSecret := obj.Annotations[config.JobAcquisitionTokenSecretAnnotation]
		// Job metadata we care about:
		// - Name
		// - Labels
		// Job metadata we don't care about:
		obj.DeletionTimestamp = nil
		obj.DeletionGracePeriodSeconds = nil
		obj.Annotations = nil
		if jobAcquisitionTokenSecret != "" {
			obj.Annotations = map[string]string{config.JobAcquisitionTokenSecretAnnotation: jobAcquisitionTokenSecret}
		}
		obj.OwnerReferences = nil
		obj.Finalizers = nil
		obj.ManagedFields = nil

		// Job spec fields we might care about after creation:
		// - ActiveDeadlineSeconds
		// - TTLSecondsAfterFinished

		// Job spec fields we don't care about after creation:
		obj.Spec.Parallelism = nil
		obj.Spec.Completions = nil
		obj.Spec.PodFailurePolicy = nil
		obj.Spec.SuccessPolicy = nil
		obj.Spec.BackoffLimit = nil
		obj.Spec.BackoffLimitPerIndex = nil
		obj.Spec.MaxFailedIndexes = nil
		obj.Spec.Selector = nil
		obj.Spec.ManualSelector = nil
		obj.Spec.Template = corev1.PodTemplateSpec{}
		obj.Spec.CompletionMode = nil
		obj.Spec.Suspend = nil
		obj.Spec.PodReplacementPolicy = nil
		obj.Spec.ManagedBy = nil

		// Job status fields we (might) care about:
		// - Conditions
		// - StartTime
		// - CompletionTime
		// - Active
		// - Succeeded
		// - Failed
		// - Terminating
		// - UncountedTerminatedPods
		// - Ready
		// Status fields we don't care about:
		obj.Status.CompletedIndexes = ""
		obj.Status.FailedIndexes = nil
		return obj, nil
	}
	return obj, nil
}

// fetchAgentToken fetches the agent token from the agent token secret.
func fetchAgentToken(ctx context.Context, logger *slog.Logger, k8sClient kubernetes.Interface, namespace, agentTokenSecretName string) (string, error) {
	// Need to fetch the agent token ourselves.
	tokenSecret, err := k8sClient.CoreV1().Secrets(namespace).Get(ctx, agentTokenSecretName, metav1.GetOptions{})
	if err != nil {
		logger.Error("fetching agent token from secret", "error", err)
		return "", err
	}
	agentToken := string(tokenSecret.Data[agentTokenKey])
	if agentToken == "" {
		logger.Error("agent token is empty")
		return "", errors.New("agent token is empty")
	}
	return agentToken, nil
}
