package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/buildkite/agent-stack-k8s/v2/internal/controller/agenttags"
	"github.com/buildkite/agent-stack-k8s/v2/internal/version"
	"github.com/buildkite/stacksapi"
)

func isDefaultQueue(queue string) bool {
	// All of these mean "use the default queue for this cluster"
	return slices.Contains([]string{stacksapi.DefaultQueue, "~", "-"}, queue)
}

// AgentClient is a client for Agent API methods for retrieving jobs.
type AgentClient struct {
	endpoint        *url.URL
	httpClient      *http.Client
	token           string
	stacksAPIClient *stacksapi.Client

	clusterID string
	queue     string
	stack     *stacksapi.RegisterStackResponse

	logger *slog.Logger

	notificationBatcher         *notificationBatcher
	notificationBatcherCancelFn context.CancelFunc
}

// DefaultHTTPTimeout is the default timeout for HTTP clients.
const DefaultHTTPTimeout = 60 * time.Second

type AgentClientOpts struct {
	Token           string
	Endpoint        string
	ClusterID       string
	Queue           string
	StackID         string
	AgentQueryRules []string
	Logger          *slog.Logger
	HTTPTimeout     time.Duration

	// LogHTTPPayloads enables logging of full HTTP request and
	// response bodies. This may expose sensitive data in logs.
	LogHTTPPayloads bool
}

func NewAgentClient(ctx context.Context, opts AgentClientOpts) (*AgentClient, error) {
	if opts.Endpoint == "" {
		opts.Endpoint = "https://agent.buildkite.com/v3"
	}

	if opts.ClusterID == "" {
		opts.ClusterID = "unclustered"
	}

	if opts.HTTPTimeout == 0 {
		opts.HTTPTimeout = DefaultHTTPTimeout
	}

	endpointURL, err := url.Parse(opts.Endpoint)
	if err != nil {
		return nil, err
	}

	// A timed-out HTTP/2 request cancels its stream but can leave a silent
	// connection in the pool. Probe it before the default request timeout.
	// net/http doesn't do this by default: https://github.com/golang/go/issues/36026.
	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	baseTransport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 30 * time.Second,
		PingTimeout:     15 * time.Second,
	}
	transport := newReconnectTransport(baseTransport)

	client := &AgentClient{
		endpoint: endpointURL,
		token:    opts.Token,
		httpClient: &http.Client{
			Timeout:   opts.HTTPTimeout,
			Transport: NewLogTransport(transport, opts.Logger.With("component", "job-acquisition-tokens"), false),
		},
		clusterID: opts.ClusterID,
		queue:     opts.Queue,
		logger:    opts.Logger,
	}

	clientOpts := []stacksapi.ClientOpt{
		stacksapi.WithLogger(opts.Logger.With("component", "stacksapi")),
		stacksapi.WithBaseURL(endpointURL),
		stacksapi.WithHTTPClient(&http.Client{
			Timeout:   opts.HTTPTimeout,
			Transport: transport,
		}),
		stacksapi.PrependToUserAgent("agent-stack-k8s/" + version.Version()),
	}
	if opts.LogHTTPPayloads {
		clientOpts = append(clientOpts, stacksapi.LogHTTPPayloads())
	}

	client.stacksAPIClient, err = stacksapi.NewClient(opts.Token, clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("couldn't create Buildkite Stacks API client: %w", err)
	}

	stackKey := opts.StackID
	if stackKey == "" {
		stackKey = "agent-stack-k8s"
	}

	client.notificationBatcher = newNotificationBatcher(stackKey, client.stacksAPIClient, opts.Logger)
	stack, _, err := client.stacksAPIClient.RegisterStack(ctx, stacksapi.RegisterStackRequest{
		Type:     stacksapi.StackTypeKubernetes,
		QueueKey: opts.Queue,
		Key:      stackKey,
		Metadata: map[string]string{},
	})
	if err != nil {
		return nil, fmt.Errorf("registering stack with Buildkite Stacks API: %w", err)
	}

	client.stack = stack

	return client, nil
}

// Starting internal goroutines for AgentClient.
func (e *AgentClient) Start(ctx context.Context) error {
	ctxWithCancel, cancel := context.WithCancel(ctx)
	e.notificationBatcherCancelFn = cancel
	return e.notificationBatcher.start(ctxWithCancel)
}

// Ends all internal goroutines and wait for them to finish pending works.
func (e *AgentClient) Stop() {
	e.notificationBatcherCancelFn()
	e.notificationBatcher.waitDone()
}

// AgentError is the JSON object of the response body returned when the HTTP
// status code is not success. It doubles as a Go error.
type AgentError struct {
	Message string `json:"message"`

	Status     string `json:"-"`
	StatusCode int    `json:"-"`
}

func (e AgentError) Error() string { return e.Message }

// Permanent reports if the error is not transient (i.e. a 4xx status code that
// isn't 429).
func (e AgentError) Permanent() bool {
	return e.StatusCode >= 400 && e.StatusCode < 500 && e.StatusCode != 429
}

// IsPermanentError reports whether err is a non-nil Permanent AgentError.
func IsPermanentError(err error) bool {
	if err == nil {
		return false
	}
	var stackResponseError *stacksapi.ErrorResponse
	if errors.As(err, &stackResponseError) {
		return !stackResponseError.IsRetryableStatus()
	}
	var agentErr AgentError
	if !errors.As(err, &agentErr) {
		return false
	}
	return agentErr.Permanent()
}

type ClusterQueue struct {
	ID     string `json:"id"`
	Paused bool   `json:"paused"`
}

type PageInfo struct {
	HasNextPage bool   `json:"has_next_page"`
	EndCursor   string `json:"end_cursor"`
}

// AgentScheduledJobs is the response object from the scheduled_jobs path.
type AgentScheduledJobs struct {
	Jobs         []*AgentScheduledJob `json:"jobs"`
	ClusterQueue ClusterQueue         `json:"cluster_queue"`
	PageInfo     PageInfo             `json:"page_info"`
}

// AgentScheduledJob is enough job information to prioritise and decide on
// sending a job through the controller's pipeline to run. It doesn't have
// enough info to actually run the job.
type AgentScheduledJob struct {
	ID              string   `json:"id"`
	Priority        int      `json:"priority"`
	AgentQueryRules []string `json:"agent_query_rules"`

	// added by GetScheduledJobs to track end-to-end latency
	QueriedAt time.Time `json:"-"`

	JobAcquisitionToken JobAcquisitionToken `json:"-"`
}

type JobAcquisitionToken string

type IssueJobAcquisitionTokensRequest struct {
	JobUUIDs             []string `json:"job_uuids"`
	TokenLifetimeSeconds *int     `json:"token_lifetime_seconds,omitempty"`
}

type IssuedJobAcquisitionToken struct {
	JobUUID             string              `json:"job_uuid"`
	JobAcquisitionToken JobAcquisitionToken `json:"job_acquisition_token"`
	ExpiresAt           time.Time           `json:"expires_at"`
}

type IssueJobAcquisitionTokensResponse struct {
	JobAcquisitionTokens []IssuedJobAcquisitionToken `json:"job_acquisition_tokens"`
	NotIssued            []string                    `json:"not_issued"`
}

// GetScheduledJobs gets a page of jobs that could be run.
func (c *AgentClient) GetScheduledJobs(ctx context.Context, afterCursor string, limit int) (*AgentScheduledJobs, time.Duration, error) {
	req := stacksapi.ListScheduledJobsRequest{
		StackKey:        c.stack.Key,
		ClusterQueueKey: c.stack.ClusterQueueKey,
		PageSize:        limit,
		StartCursor:     afterCursor,
	}

	// No retry, the monitor loop handles retries
	resp, header, err := c.stacksAPIClient.ListScheduledJobs(ctx, req, stacksapi.WithNoRetry())
	if err != nil {
		return nil, 0, err
	}

	jobs := make([]*AgentScheduledJob, 0, len(resp.Jobs))
	now := time.Now()
	for _, j := range resp.Jobs {
		asj := &AgentScheduledJob{
			ID:              j.ID,
			Priority:        j.Priority,
			AgentQueryRules: c.normaliseAgentQueryRules(j.AgentQueryRules),
			QueriedAt:       now,
		}
		jobs = append(jobs, asj)
	}

	return &AgentScheduledJobs{
		Jobs: jobs,
		ClusterQueue: ClusterQueue{
			ID:     resp.ClusterQueue.ID,
			Paused: resp.ClusterQueue.Paused,
		},
		PageInfo: PageInfo{
			HasNextPage: resp.PageInfo.HasNextPage,
			EndCursor:   resp.PageInfo.EndCursor,
		},
	}, readRetryAfter(header), nil
}

func (c *AgentClient) normaliseAgentQueryRules(rules []string) []string {
	if isDefaultQueue(c.queue) {
		// When we poll from default queue, we don't know the queue key, so in rest of the system queue="".
		// The job might contain a queue key `agents: queue: default`, in that case it will cause mismatch in local
		// job queue key "" vs our configuration queue key "default".
		return agenttags.RemoveTag(rules, "queue")
	} else {
		// Ensure the job has the queue tag. We queried a queue-specific
		// endpoint, but it may be the default queue, which doesn't require
		// `agents: queue: ...`, so the queue tag might not be present.
		return agenttags.SetTag(rules, "queue", c.queue)
	}
}

type AgentJob struct {
	ID      string            `json:"id"`
	Command string            `json:"command"`
	Env     map[string]string `json:"env"`
}

// GetJobToRun gets info about a specific job needed to run it.
func (c *AgentClient) GetJobToRun(ctx context.Context, id string) (result *AgentJob, retryAfter time.Duration, err error) {
	job, header, err := c.stacksAPIClient.GetJob(
		ctx,
		stacksapi.GetJobRequest{
			StackKey: c.stack.Key,
			JobUUID:  id,
		},
		// The caller handles the retry, we may not want that in the future
		stacksapi.WithNoRetry(),
	)
	if err != nil {
		return nil, readRetryAfter(header), err
	}
	return &AgentJob{
		ID:      job.ID,
		Env:     job.Env,
		Command: job.Command,
	}, readRetryAfter(header), err
}

// AgentJobState describes the current state of a job.
type AgentJobState struct {
	ID    string   `json:"id"`
	State JobState `json:"state"`
}

// GetJobState gets the state of a specific job.
func (c *AgentClient) GetJobState(ctx context.Context, id string) (result *AgentJobState, retryAfter time.Duration, err error) {
	// Use the batch API as a shim when useStackAPI is on.
	state, retryAfter, err := c.GetJobStates(ctx, []string{id})
	if err != nil {
		return nil, retryAfter, err
	}
	return &AgentJobState{
		ID:    id,
		State: state[id],
	}, retryAfter, nil
}

// GetJobStates gets state for a batch of jobs.
func (c *AgentClient) GetJobStates(ctx context.Context, ids []string) (result map[string]JobState, retryAfter time.Duration, err error) {
	req := stacksapi.GetJobStatesRequest{
		StackKey: c.stack.Key,
		JobUUIDs: ids,
	}
	statesResp, header, err := c.stacksAPIClient.GetJobStates(ctx, req)
	if err != nil {
		return nil, 0, err
	}
	result = make(map[string]JobState, len(statesResp.States))
	for k, v := range statesResp.States {
		result[k] = JobState(v)
	}
	return result, readRetryAfter(header), err
}

// ReserveJobs reserves a batch of jobs. reservationExpirySeconds controls how
// long the reservation is held; 0 means use the server default (900 seconds / 15 minutes).
func (c *AgentClient) ReserveJobs(ctx context.Context, ids []string, reservationExpirySeconds int) (*stacksapi.BatchReserveJobsResponse, time.Duration, error) {
	reservations, header, err := c.stacksAPIClient.BatchReserveJobs(ctx, stacksapi.BatchReserveJobsRequest{
		StackKey:                 c.stack.Key,
		JobUUIDs:                 ids,
		ReservationExpirySeconds: reservationExpirySeconds,
	}, stacksapi.WithNoRetry())
	if err != nil {
		return nil, 0, err
	}

	return reservations, readRetryAfter(header), nil
}

func (c *AgentClient) IssueJobAcquisitionTokens(ctx context.Context, ids []string, tokenLifetimeSeconds int) (*IssueJobAcquisitionTokensResponse, time.Duration, error) {
	if len(ids) > 1000 {
		return nil, 0, fmt.Errorf("job acquisition token request contains %d UUIDs, maximum is 1000", len(ids))
	}
	if tokenLifetimeSeconds < 0 || tokenLifetimeSeconds > 3600 {
		return nil, 0, fmt.Errorf("job acquisition token lifetime must be between 1 and 3600 seconds, or 0 to use the server default")
	}
	request := IssueJobAcquisitionTokensRequest{JobUUIDs: ids}
	if tokenLifetimeSeconds > 0 {
		request.TokenLifetimeSeconds = &tokenLifetimeSeconds
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, 0, err
	}
	u := c.endpoint.JoinPath("stacks", c.stack.Key, "job-acquisition-tokens")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("creating job acquisition token request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Token %s", c.token))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agent-stack-k8s/"+version.Version())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		if resp.StatusCode >= 400 {
			return nil, readRetryAfter(resp.Header), decodeError(resp)
		}
		return nil, readRetryAfter(resp.Header), fmt.Errorf("issuing job acquisition tokens returned %s, want 201 Created", resp.Status)
	}
	return decodeResponse[IssueJobAcquisitionTokensResponse](resp)
}

func (c *AgentClient) DeregisterStack(ctx context.Context) error {
	if c.stacksAPIClient == nil {
		return nil
	}

	_, err := c.stacksAPIClient.DeregisterStack(ctx, c.stack.Key, stacksapi.WithNoRetry())
	return err
}

func (c *AgentClient) FailJob(ctx context.Context, jobUUID string, errorDetail string) error {
	req := stacksapi.FinishJobRequest{
		StackKey:   c.stack.Key,
		JobUUID:    jobUUID,
		ExitStatus: -1,
		Detail:     errorDetail,
	}

	_, err := c.stacksAPIClient.FinishJob(ctx, req)
	return err
}

// CreateStackNotification queues a stack notification for a job to be sent in a batch.
func (c *AgentClient) CreateStackNotification(ctx context.Context, jobUUID string, detail string) {
	const croppedMessage = "… (cropped)"
	const maxDetailSize = 255 - len(croppedMessage)

	if len(detail) > maxDetailSize {
		c.logger.Warn("Stack notification detail exceeds character limit, cropping", "original_size", len(detail))
		detail = detail[:maxDetailSize] + croppedMessage
	}

	err := c.notificationBatcher.add(ctx, stacksapi.StackNotification{
		JobUUID: jobUUID,
		Detail:  detail,
		// These notifications may be ingested out of order
		Timestamp: time.Now(),
	})
	if err != nil {
		c.logger.Error("Abort sending Stack notification", "error", err)
	}
}

func decodeResponse[T any](resp *http.Response) (result *T, retryAfter time.Duration, err error) {
	retryAfter = readRetryAfter(resp.Header)

	if resp.StatusCode >= 400 {
		return nil, retryAfter, decodeError(resp)
	}

	result = new(T)
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return nil, retryAfter, err
	}
	return result, retryAfter, nil
}

func decodeError(resp *http.Response) error {
	ae := AgentError{
		Status:     resp.Status,
		StatusCode: resp.StatusCode,
	}
	if err := json.NewDecoder(resp.Body).Decode(&ae); err != nil {
		return fmt.Errorf("while decoding error response on %q: %w", resp.Status, err)
	}
	return ae
}

func readRetryAfter(headers http.Header) time.Duration {
	h := headers.Get("Retry-After")
	if h == "" {
		return 0
	}
	ra, err := time.ParseDuration(h + "s")
	if err != nil {
		return 0
	}
	return ra
}
