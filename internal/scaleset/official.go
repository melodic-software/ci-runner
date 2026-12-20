package scaleset

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	actionsscale "github.com/actions/scaleset"
)

const (
	OfficialClientVersion = "v0.5.0"
	OfficialClientCommit  = "af394d86c0d5024225238b0209043c70193bcfe6"
)

type JobStart struct {
	PoolID           string
	RunnerName       string
	JobID            string
	RunnerAssignedAt time.Time
}

type JobCompletion struct {
	PoolID           string
	RunnerName       string
	JobID            string
	Result           string
	RunnerAssignedAt time.Time
}

type JobEventBatch struct {
	Started   []JobStart
	Completed []JobCompletion
}

type JobEventSink interface {
	JobStarted(context.Context, string, string, string, time.Time) error
	// JobCompleted receives only completions with an exact runner identity.
	// Valid canceled-before-assignment events are not runner-indexable and are
	// acknowledged without calling this method.
	JobCompleted(context.Context, JobCompletion) error
}

// BatchJobEventSink is an optional extension of JobEventSink that persists all
// lifecycle events from one message under a single store transaction.
type BatchJobEventSink interface {
	RecordBatch(context.Context, JobEventBatch) error
}

type DiscardJobEventSink struct{}

func (DiscardJobEventSink) JobStarted(context.Context, string, string, string, time.Time) error {
	return nil
}
func (DiscardJobEventSink) JobCompleted(context.Context, JobCompletion) error {
	return nil
}

type JobEventObserver interface {
	// Observations are best-effort telemetry after lifecycle validation,
	// durable persistence, and successful message acknowledgement. They must
	// not influence job acquisition.
	ObserveJobStarted(context.Context, string, time.Duration)
	ObserveJobCompleted(context.Context, string, string, bool)
}

type DiscardJobEventObserver struct{}

func (DiscardJobEventObserver) ObserveJobStarted(context.Context, string, time.Duration)  {}
func (DiscardJobEventObserver) ObserveJobCompleted(context.Context, string, string, bool) {}

// OfficialOptions contains only controller identity and transport policy.
// Credentials are fetched by SecretID from SecretStore and remain in memory.
type OfficialOptions struct {
	HostID         string
	Version        string
	CommitSHA      string
	RequestTimeout time.Duration
	Secrets        SecretStore
	Events         JobEventSink
	Observer       JobEventObserver
	Factory        officialFactory
}

const ensureCacheTTL = 5 * time.Minute

type OfficialClient struct {
	opts OfficialOptions
	now  func() time.Time

	mu         sync.RWMutex
	targets    map[string]*officialTarget
	byScaleSet map[int64]*officialTarget
	activeJobs map[string]map[string]string
}

type officialTarget struct {
	mu sync.Mutex

	definition Definition
	api        officialAPI
	scaleSet   *actionsscale.RunnerScaleSet
	session    officialSession
	sessionID  string
	ensuredAt  time.Time
	lastID     int
	statistics actionsscale.RunnerScaleSetStatistic
	pendingAck Identity
}

func NewOfficialClient(options OfficialOptions) (*OfficialClient, error) {
	if options.HostID == "" || options.Version == "" || options.RequestTimeout <= 0 || options.Secrets == nil {
		return nil, errors.New("official scale-set client requires host ID, version, request timeout, and secret store")
	}
	if options.Events == nil {
		options.Events = DiscardJobEventSink{}
	}
	if options.Observer == nil {
		options.Observer = DiscardJobEventObserver{}
	}
	if options.Factory == nil {
		options.Factory = &defaultOfficialFactory{options: options}
	}
	return &OfficialClient{
		opts: options, now: time.Now, targets: map[string]*officialTarget{}, byScaleSet: map[int64]*officialTarget{},
		activeJobs: map[string]map[string]string{},
	}, nil
}

func (c *OfficialClient) Ensure(ctx context.Context, definition Definition, previous *Identity) (Identity, error) {
	if err := validateDefinition(definition); err != nil {
		return Identity{}, &Error{Kind: ErrorInvalid, Operation: "ensure", Err: err}
	}
	target, err := c.targetClient(ctx, definition)
	if err != nil {
		return Identity{}, translateOfficialError("create client", err)
	}
	target.mu.Lock()
	defer target.mu.Unlock()

	now := c.currentTime()
	if previous != nil &&
		target.session != nil &&
		target.scaleSet != nil &&
		int64(target.scaleSet.ID) == previous.ScaleSetID &&
		target.sessionID == previous.ListenerID &&
		target.session.Session().SessionID.String() == target.sessionID &&
		sameDefinition(target.definition, definition) &&
		!target.ensuredAt.IsZero() && now.Sub(target.ensuredAt) < ensureCacheTTL {
		return Identity{ScaleSetID: int64(target.scaleSet.ID), ListenerID: target.sessionID}, nil
	}

	groupID, err := runnerGroupID(ctx, target.api, definition.RunnerGroup)
	if err != nil {
		return Identity{}, translateOfficialError("get runner group", err)
	}
	var current *actionsscale.RunnerScaleSet
	if previous != nil && previous.ScaleSetID > 0 && previous.ScaleSetID <= math.MaxInt {
		current, err = target.api.GetRunnerScaleSetByID(ctx, int(previous.ScaleSetID))
		if err != nil {
			current, err = target.api.GetRunnerScaleSet(ctx, groupID, definition.ScaleSetName)
		}
	} else {
		current, err = target.api.GetRunnerScaleSet(ctx, groupID, definition.ScaleSetName)
	}
	if err != nil {
		return Identity{}, translateOfficialError("get runner scale set", err)
	}
	desiredLabels := buildLabels(definition)
	if current == nil {
		current, err = target.api.CreateRunnerScaleSet(ctx, &actionsscale.RunnerScaleSet{
			Name: definition.ScaleSetName, RunnerGroupID: groupID, Labels: desiredLabels,
			RunnerSetting: actionsscale.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return Identity{}, translateOfficialError("create runner scale set", err)
		}
	} else {
		if current.Name != definition.ScaleSetName || current.RunnerGroupID != groupID {
			return Identity{}, &Error{Kind: ErrorConflict, Operation: "ensure", Err: errors.New("persisted scale set does not match configured name and runner group")}
		}
		if !current.RunnerSetting.DisableUpdate || !sameLabels(current.Labels, desiredLabels) {
			updated := *current
			updated.Labels = desiredLabels
			updated.RunnerSetting.DisableUpdate = true
			current, err = target.api.UpdateRunnerScaleSet(ctx, current.ID, &updated)
			if err != nil {
				return Identity{}, translateOfficialError("update runner scale set", err)
			}
		}
	}
	if current == nil || current.ID <= 0 {
		return Identity{}, &Error{Kind: ErrorInvalid, Operation: "ensure", Err: errors.New("GitHub returned an empty scale-set identity")}
	}

	forceNewSession := target.session != nil && (previous == nil || target.session.Session().SessionID.String() != target.sessionID)
	if target.session == nil || target.scaleSet == nil || target.scaleSet.ID != current.ID || forceNewSession {
		if target.session != nil {
			_ = target.session.Close(context.WithoutCancel(ctx))
			target.session = nil
		}
		session, sessionErr := target.api.MessageSession(ctx, current.ID, c.opts.HostID+"-"+definition.TargetID)
		if sessionErr != nil {
			return Identity{}, translateOfficialError("create message session", sessionErr)
		}
		initial := session.Session()
		if initial.Statistics == nil || initial.SessionID.String() == "00000000-0000-0000-0000-000000000000" {
			_ = session.Close(context.WithoutCancel(ctx))
			return Identity{}, &Error{Kind: ErrorInvalid, Operation: "create message session", Err: errors.New("GitHub returned an invalid initial session")}
		}
		target.session = session
		target.sessionID = initial.SessionID.String()
		if target.pendingAck != (Identity{ScaleSetID: int64(current.ID), ListenerID: target.sessionID}) {
			target.lastID = 0
			target.statistics = *initial.Statistics
			target.pendingAck = Identity{}
		}
	}
	target.definition = definition
	target.scaleSet = current
	target.ensuredAt = c.currentTime()

	c.mu.Lock()
	for id, existing := range c.byScaleSet {
		if existing == target && id != int64(current.ID) {
			delete(c.byScaleSet, id)
		}
	}
	c.byScaleSet[int64(current.ID)] = target
	c.mu.Unlock()
	return Identity{ScaleSetID: int64(current.ID), ListenerID: target.sessionID}, nil
}

func (t *officialTarget) checkSession(identity Identity) error {
	if t.session == nil || t.sessionID != identity.ListenerID || t.session.Session().SessionID.String() != t.sessionID {
		return &Error{Kind: ErrorNotFound, Operation: "poll", Err: errors.New("message-session identity changed")}
	}
	return nil
}

func (c *OfficialClient) Statistics(ctx context.Context, identity Identity, maxCapacity int) (Statistics, error) {
	if maxCapacity < 0 {
		return Statistics{}, &Error{Kind: ErrorInvalid, Operation: "poll", Err: errors.New("max capacity must not be negative")}
	}
	c.mu.RLock()
	target := c.byScaleSet[identity.ScaleSetID]
	c.mu.RUnlock()
	if target == nil {
		return Statistics{}, &Error{Kind: ErrorNotFound, Operation: "poll", Err: errors.New("scale-set session is not initialized")}
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if err := target.checkSession(identity); err != nil {
		return Statistics{}, err
	}
	message, err := target.session.GetMessage(ctx, target.lastID, maxCapacity)
	if changed := target.checkSession(identity); changed != nil {
		return Statistics{}, changed
	}
	if err != nil {
		return Statistics{}, translateOfficialError("poll", err)
	}
	if message == nil {
		if target.pendingAck == identity {
			return Statistics{}, &Error{Kind: ErrorTransport, Operation: "poll", Err: ErrStatisticsStale}
		}
		return Statistics{TotalAssignedJobs: target.statistics.TotalAssignedJobs}, nil
	}
	target.pendingAck = identity
	if message.Statistics == nil {
		return Statistics{}, &Error{Kind: ErrorInvalid, Operation: "poll", Err: errors.New("message did not contain authoritative statistics")}
	}
	startedJobIDs := make(map[string]struct{}, len(message.JobStartedMessages))
	for _, started := range message.JobStartedMessages {
		if started == nil || strings.TrimSpace(started.JobID) == "" {
			return Statistics{}, &Error{Kind: ErrorInvalid, Operation: "validate job-started event", Err: errors.New("job-started event is nil or missing its job ID")}
		}
		startedJobIDs[strings.TrimSpace(started.JobID)] = struct{}{}
	}
	identifiedCompletions := make([]*actionsscale.JobCompleted, 0, len(message.JobCompletedMessages))
	for _, completed := range message.JobCompletedMessages {
		identified, validationErr := validateJobCompletion(completed)
		if validationErr != nil {
			return Statistics{}, &Error{Kind: ErrorInvalid, Operation: "validate job-completed event", Err: validationErr}
		}
		if !identified {
			jobID := strings.TrimSpace(completed.JobID)
			if _, startedInBatch := startedJobIDs[jobID]; startedInBatch {
				return Statistics{}, &Error{Kind: ErrorInvalid, Operation: "validate job-completed event", Err: errors.New("anonymous completion conflicts with a job-started event in the same batch")}
			}
			if _, alreadyActive := c.activeRunnerForJob(target.definition.TargetID, jobID); alreadyActive {
				return Statistics{}, &Error{Kind: ErrorInvalid, Operation: "validate job-completed event", Err: errors.New("anonymous completion conflicts with an active runner job")}
			}
			continue
		}
		identifiedCompletions = append(identifiedCompletions, completed)
	}
	if batchSink, ok := c.opts.Events.(BatchJobEventSink); ok && (len(message.JobStartedMessages) > 0 || len(identifiedCompletions) > 0) {
		batch := JobEventBatch{
			Started:   make([]JobStart, 0, len(message.JobStartedMessages)),
			Completed: make([]JobCompletion, 0, len(identifiedCompletions)),
		}
		for _, started := range message.JobStartedMessages {
			batch.Started = append(batch.Started, JobStart{
				PoolID:           target.definition.TargetID,
				RunnerName:       started.RunnerName,
				JobID:            started.JobID,
				RunnerAssignedAt: started.RunnerAssignTime,
			})
		}
		for _, completed := range identifiedCompletions {
			batch.Completed = append(batch.Completed, JobCompletion{
				PoolID:           target.definition.TargetID,
				RunnerName:       completed.RunnerName,
				JobID:            completed.JobID,
				Result:           completed.Result,
				RunnerAssignedAt: completed.RunnerAssignTime,
			})
		}
		if err := batchSink.RecordBatch(ctx, batch); err != nil {
			return Statistics{}, &Error{Kind: ErrorTransport, Operation: "persist job events", Err: err}
		}
	} else {
		for _, started := range message.JobStartedMessages {
			if err := c.opts.Events.JobStarted(ctx, target.definition.TargetID, started.RunnerName, started.JobID, started.RunnerAssignTime); err != nil {
				return Statistics{}, &Error{Kind: ErrorTransport, Operation: "persist job-started event", Err: err}
			}
		}
		for _, completed := range identifiedCompletions {
			if err := c.opts.Events.JobCompleted(ctx, JobCompletion{
				PoolID:           target.definition.TargetID,
				RunnerName:       completed.RunnerName,
				JobID:            completed.JobID,
				Result:           completed.Result,
				RunnerAssignedAt: completed.RunnerAssignTime,
			}); err != nil {
				return Statistics{}, &Error{Kind: ErrorTransport, Operation: "persist job-completed event", Err: err}
			}
		}
	}
	for _, started := range message.JobStartedMessages {
		c.setActiveJob(target.definition.TargetID, started.RunnerName, started.JobID)
	}
	for _, completed := range identifiedCompletions {
		c.clearActiveJob(target.definition.TargetID, completed.RunnerName)
	}
	err = target.session.DeleteMessage(context.WithoutCancel(ctx), message.MessageID)
	if changed := target.checkSession(identity); changed != nil {
		return Statistics{}, changed
	}
	if err != nil {
		return Statistics{}, translateOfficialError("acknowledge message", err)
	}
	target.pendingAck = Identity{}
	target.lastID = message.MessageID
	target.statistics = *message.Statistics
	jobStartObservedAt := time.Now().UTC()
	for _, started := range message.JobStartedMessages {
		visibilityLag := time.Duration(0)
		if !started.RunnerAssignTime.IsZero() && jobStartObservedAt.After(started.RunnerAssignTime) {
			visibilityLag = jobStartObservedAt.Sub(started.RunnerAssignTime)
		}
		c.opts.Observer.ObserveJobStarted(ctx, target.definition.TargetID, visibilityLag)
	}
	for _, completed := range message.JobCompletedMessages {
		c.opts.Observer.ObserveJobCompleted(ctx, target.definition.TargetID, completed.Result, completed.RunnerID > 0)
	}
	if len(message.JobAvailableMessages) > 0 {
		requestIDs := make([]int64, 0, len(message.JobAvailableMessages))
		for _, available := range message.JobAvailableMessages {
			requestIDs = append(requestIDs, available.RunnerRequestID)
		}
		_, err := target.session.AcquireJobs(context.WithoutCancel(ctx), requestIDs)
		if changed := target.checkSession(identity); changed != nil {
			return Statistics{}, changed
		}
		if err != nil {
			return Statistics{}, translateOfficialError("acquire jobs", err)
		}
	}
	return Statistics{TotalAssignedJobs: target.statistics.TotalAssignedJobs}, nil
}

func validateJobCompletion(completed *actionsscale.JobCompleted) (bool, error) {
	if completed == nil {
		return false, errors.New("job-completed event is nil")
	}
	if strings.TrimSpace(completed.JobID) == "" {
		return false, errors.New("job-completed event is missing its job ID")
	}
	result := strings.TrimSpace(completed.Result)
	if result == "" {
		return false, errors.New("job-completed event is missing its result")
	}
	if completed.RunnerID == 0 && completed.RunnerName == "" {
		if !completed.RunnerAssignTime.IsZero() {
			return false, errors.New("job-completed event without a runner identity has a runner assignment time")
		}
		if !strings.EqualFold(result, "canceled") && !strings.EqualFold(result, "cancelled") {
			return false, errors.New("job-completed event without a runner identity must be canceled")
		}
		return false, nil
	}
	if completed.RunnerID <= 0 || strings.TrimSpace(completed.RunnerName) == "" {
		return false, errors.New("job-completed event has a partial runner identity")
	}
	return true, nil
}

func (c *OfficialClient) CreateJITConfig(ctx context.Context, identity Identity, runnerName string) (JITConfig, error) {
	if runnerName == "" {
		return JITConfig{}, &Error{Kind: ErrorInvalid, Operation: "create JIT configuration", Err: errors.New("runner name is required")}
	}
	c.mu.RLock()
	target := c.byScaleSet[identity.ScaleSetID]
	c.mu.RUnlock()
	if target == nil {
		return JITConfig{}, &Error{Kind: ErrorNotFound, Operation: "create JIT configuration", Err: errors.New("scale set is not initialized")}
	}
	if identity.ScaleSetID <= 0 || identity.ScaleSetID > math.MaxInt {
		return JITConfig{}, &Error{Kind: ErrorInvalid, Operation: "create JIT configuration", Err: errors.New("scale-set ID is out of range")}
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	result, err := target.api.GenerateJITConfig(ctx, &actionsscale.RunnerScaleSetJitRunnerSetting{Name: runnerName}, int(identity.ScaleSetID))
	if err != nil {
		return JITConfig{}, translateOfficialError("create JIT configuration", err)
	}
	if result == nil || result.EncodedJITConfig == "" || result.Runner == nil || result.Runner.ID <= 0 || result.Runner.Name != runnerName {
		return JITConfig{}, &Error{Kind: ErrorInvalid, Operation: "create JIT configuration", Err: errors.New("GitHub returned an invalid JIT runner response")}
	}
	return NewRunnerJITConfig([]byte(result.EncodedJITConfig), int64(result.Runner.ID)), nil
}

func (c *OfficialClient) RunnerRegistered(ctx context.Context, poolID string, runnerID int64, runnerName string) (bool, error) {
	if poolID == "" || runnerID <= 0 || runnerID > math.MaxInt || runnerName == "" {
		return false, &Error{Kind: ErrorInvalid, Operation: "get runner", Err: errors.New("pool ID, positive runner ID, and runner name are required")}
	}
	c.mu.RLock()
	target := c.targets[poolID]
	c.mu.RUnlock()
	if target == nil {
		return false, &Error{Kind: ErrorNotFound, Operation: "get runner", Err: errors.New("scale-set target is not initialized")}
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if target.scaleSet == nil || target.scaleSet.ID <= 0 {
		return false, &Error{Kind: ErrorNotFound, Operation: "get runner", Err: errors.New("scale set is not initialized")}
	}
	runner, err := target.api.GetRunner(ctx, int(runnerID))
	if err != nil {
		if errors.Is(err, actionsscale.RunnerNotFoundError) {
			return false, nil
		}
		return false, translateOfficialError("get runner", err)
	}
	if runner == nil || int64(runner.ID) != runnerID || runner.Name != runnerName || runner.RunnerScaleSetID != 0 && runner.RunnerScaleSetID != target.scaleSet.ID {
		return false, &Error{Kind: ErrorInvalid, Operation: "get runner", Err: errors.New("GitHub returned a mismatched runner identity")}
	}
	return true, nil
}

func (c *OfficialClient) RemoveRunner(ctx context.Context, poolID string, runnerID int64) error {
	if poolID == "" || runnerID <= 0 {
		return &Error{Kind: ErrorInvalid, Operation: "remove runner", Err: errors.New("pool ID and positive runner ID are required")}
	}
	c.mu.RLock()
	target := c.targets[poolID]
	c.mu.RUnlock()
	if target == nil {
		return &Error{Kind: ErrorNotFound, Operation: "remove runner", Err: errors.New("scale-set target is not initialized")}
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if err := target.api.RemoveRunner(ctx, runnerID); err != nil {
		return translateOfficialError("remove runner", err)
	}
	return nil
}

func (c *OfficialClient) ActiveJob(poolID, runnerName string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	jobID, ok := c.activeJobs[poolID][runnerName]
	return jobID, ok
}

// Close deletes message sessions only. It deliberately preserves scale sets;
// permanent uninstall must call DeleteScaleSet explicitly.
func (c *OfficialClient) Close(ctx context.Context) error {
	c.mu.RLock()
	targets := slices.Collect(maps.Values(c.targets))
	c.mu.RUnlock()
	var errs []error
	for _, target := range targets {
		target.mu.Lock()
		if target.session != nil {
			errs = append(errs, target.session.Close(ctx))
			target.session = nil
			target.ensuredAt = time.Time{}
		}
		target.mu.Unlock()
	}
	return errors.Join(errs...)
}

func (c *OfficialClient) DeleteScaleSet(ctx context.Context, scaleSetID int64) error {
	c.mu.RLock()
	target := c.byScaleSet[scaleSetID]
	c.mu.RUnlock()
	if target == nil {
		return &Error{Kind: ErrorNotFound, Operation: "uninstall", Err: errors.New("scale set is not initialized")}
	}
	if scaleSetID <= 0 || scaleSetID > math.MaxInt {
		return &Error{Kind: ErrorInvalid, Operation: "uninstall", Err: errors.New("scale-set ID is out of range")}
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if err := target.api.DeleteRunnerScaleSet(ctx, int(scaleSetID)); err != nil {
		return translateOfficialError("uninstall", err)
	}
	target.scaleSet = nil
	target.ensuredAt = time.Time{}
	return nil
}

func (c *OfficialClient) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func sameDefinition(left, right Definition) bool {
	return left.TargetID == right.TargetID &&
		left.URL == right.URL &&
		left.Scope == right.Scope &&
		left.ClientID == right.ClientID &&
		left.InstallationID == right.InstallationID &&
		left.SecretID == right.SecretID &&
		left.RunnerGroup == right.RunnerGroup &&
		left.ScaleSetName == right.ScaleSetName &&
		sameLabels(buildLabels(left), buildLabels(right))
}

func (c *OfficialClient) targetClient(ctx context.Context, definition Definition) (*officialTarget, error) {
	c.mu.RLock()
	target := c.targets[definition.TargetID]
	c.mu.RUnlock()
	if target != nil {
		if target.definition.URL != definition.URL || target.definition.ClientID != definition.ClientID || target.definition.InstallationID != definition.InstallationID || target.definition.SecretID != definition.SecretID {
			return nil, errors.New("immutable target authentication fields changed while controller is running")
		}
		return target, nil
	}
	key, err := c.opts.Secrets.PrivateKey(ctx, definition.SecretID)
	if err != nil {
		return nil, fmt.Errorf("load private key: %w", err)
	}
	api, err := c.opts.Factory.New(ctx, definition, key)
	if err != nil {
		return nil, err
	}
	target = &officialTarget{definition: definition, api: api}
	c.mu.Lock()
	if existing := c.targets[definition.TargetID]; existing != nil {
		c.mu.Unlock()
		return existing, nil
	}
	c.targets[definition.TargetID] = target
	c.mu.Unlock()
	return target, nil
}

func (c *OfficialClient) setActiveJob(poolID, runnerName, jobID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.activeJobs[poolID] == nil {
		c.activeJobs[poolID] = map[string]string{}
	}
	c.activeJobs[poolID][runnerName] = jobID
}

func (c *OfficialClient) clearActiveJob(poolID, runnerName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.activeJobs[poolID], runnerName)
}

func (c *OfficialClient) activeRunnerForJob(poolID, jobID string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for runnerName, activeJobID := range c.activeJobs[poolID] {
		if activeJobID == jobID {
			return runnerName, true
		}
	}
	return "", false
}

func validateDefinition(definition Definition) error {
	if definition.TargetID == "" || definition.URL == "" || definition.ClientID == "" || definition.InstallationID <= 0 || definition.SecretID == "" || definition.ScaleSetName == "" {
		return errors.New("target ID, URL, client ID, installation ID, secret ID, and scale-set name are required")
	}
	return nil
}

func runnerGroupID(ctx context.Context, api officialAPI, name string) (int, error) {
	if name == "" || name == actionsscale.DefaultRunnerGroup {
		return 1, nil
	}
	group, err := api.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, err
	}
	if group == nil || group.ID <= 0 {
		return 0, errors.New("GitHub returned an invalid runner group")
	}
	return group.ID, nil
}

func buildLabels(definition Definition) []actionsscale.Label {
	labels := definition.Labels
	if len(labels) == 0 {
		labels = []string{definition.ScaleSetName}
	}
	result := make([]actionsscale.Label, 0, len(labels))
	for _, label := range labels {
		result = append(result, actionsscale.Label{Name: label, Type: "System"})
	}
	return result
}

func sameLabels(a, b []actionsscale.Label) bool {
	left := make([]string, 0, len(a))
	right := make([]string, 0, len(b))
	for _, label := range a {
		left = append(left, label.Type+"\x00"+label.Name)
	}
	for _, label := range b {
		right = append(right, label.Type+"\x00"+label.Name)
	}
	slices.Sort(left)
	slices.Sort(right)
	return strings.Join(left, "\x01") == strings.Join(right, "\x01")
}

var officialStatusPattern = regexp.MustCompile(`status="([0-9]{3})`)

func translateOfficialError(operation string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: ErrorTransport, Operation: operation, Err: err}
	}
	var rateLimit *actionsscale.RateLimitError
	if errors.As(err, &rateLimit) && rateLimit.StatusCode == http.StatusTooManyRequests {
		return &Error{
			Kind: ErrorRateLimited, Operation: operation, StatusCode: http.StatusTooManyRequests,
			RetryAfterSeconds: int((rateLimit.RetryAfter + time.Second - 1) / time.Second), Err: err,
		}
	}
	if errors.Is(err, actionsscale.RunnerNotFoundError) {
		return &Error{Kind: ErrorNotFound, Operation: operation, Err: err}
	}
	kind := ErrorTransport
	status := 0
	if match := officialStatusPattern.FindStringSubmatch(err.Error()); len(match) == 2 {
		status, _ = strconv.Atoi(match[1])
		switch status {
		case http.StatusUnauthorized:
			kind = ErrorUnauthorized
		case http.StatusForbidden:
			kind = ErrorForbidden
		case http.StatusNotFound:
			kind = ErrorNotFound
		case http.StatusConflict:
			kind = ErrorConflict
		case http.StatusTooManyRequests:
			kind = ErrorRateLimited
		default:
			if status >= 500 {
				kind = ErrorServer
			} else {
				kind = ErrorInvalid
			}
		}
	}
	return &Error{Kind: kind, Operation: operation, StatusCode: status, Err: err}
}

type officialFactory interface {
	New(context.Context, Definition, SecretMaterial) (officialAPI, error)
}

type officialAPI interface {
	GetRunnerGroupByName(context.Context, string) (*actionsscale.RunnerGroup, error)
	GetRunnerScaleSet(context.Context, int, string) (*actionsscale.RunnerScaleSet, error)
	GetRunnerScaleSetByID(context.Context, int) (*actionsscale.RunnerScaleSet, error)
	CreateRunnerScaleSet(context.Context, *actionsscale.RunnerScaleSet) (*actionsscale.RunnerScaleSet, error)
	UpdateRunnerScaleSet(context.Context, int, *actionsscale.RunnerScaleSet) (*actionsscale.RunnerScaleSet, error)
	DeleteRunnerScaleSet(context.Context, int) error
	MessageSession(context.Context, int, string) (officialSession, error)
	GenerateJITConfig(context.Context, *actionsscale.RunnerScaleSetJitRunnerSetting, int) (*actionsscale.RunnerScaleSetJitRunnerConfig, error)
	GetRunner(context.Context, int) (*actionsscale.RunnerReference, error)
	RemoveRunner(context.Context, int64) error
}

type officialSession interface {
	Session() actionsscale.RunnerScaleSetSession
	GetMessage(context.Context, int, int) (*actionsscale.RunnerScaleSetMessage, error)
	DeleteMessage(context.Context, int) error
	AcquireJobs(context.Context, []int64) ([]int64, error)
	Close(context.Context) error
}

type defaultOfficialFactory struct{ options OfficialOptions }

func (f *defaultOfficialFactory) New(_ context.Context, definition Definition, key SecretMaterial) (officialAPI, error) {
	privateKey := key.Reveal()
	defer clear(privateKey)
	httpClient := actionsscale.NewHTTPClient(actionsscale.HTTPClientConfig{Timeout: f.options.RequestTimeout})
	hardenListenerTransport(httpClient)
	client, err := actionsscale.NewClientWithGitHubApp(actionsscale.ClientWithGitHubAppConfig{
		GitHubConfigURL: definition.URL,
		GitHubAppAuth: actionsscale.GitHubAppAuth{
			ClientID: definition.ClientID, InstallationID: definition.InstallationID, PrivateKey: string(privateKey),
		},
		SystemInfo: actionsscale.SystemInfo{
			System: "ci-runner", Version: f.options.Version, CommitSHA: f.options.CommitSHA, Subsystem: "controller",
		},
	}, actionsscale.WithHTTPClient(requestTimeoutClient{httpClient}), actionsscale.WithRetry(actionsscale.RetryConfig{}))
	if err != nil {
		return nil, err
	}
	return &officialAPIWrapper{Client: client}, nil
}

func hardenListenerTransport(client *http.Client) {
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return
	}
	transport.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 15 * time.Second,
	}).DialContext
	transport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 30 * time.Second,
		PingTimeout:     15 * time.Second,
	}
}

// requestTimeoutClient hides *http.Client so the SDK cannot raise a message poll's timeout to
// MessagePollTimeout: https://github.com/actions/scaleset/blob/v0.5.0/http_client.go#L543-L560
type requestTimeoutClient struct{ *http.Client }

type officialAPIWrapper struct{ *actionsscale.Client }

// MessageSession inherits the parent client's HTTP client and disabled retries.
func (c *officialAPIWrapper) MessageSession(ctx context.Context, scaleSetID int, owner string) (officialSession, error) {
	return c.MessageSessionClient(ctx, scaleSetID, owner)
}
func (c *officialAPIWrapper) GenerateJITConfig(ctx context.Context, setting *actionsscale.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*actionsscale.RunnerScaleSetJitRunnerConfig, error) {
	return c.GenerateJitRunnerConfig(ctx, setting, scaleSetID)
}

var _ Client = (*OfficialClient)(nil)
var _ JobLookup = (*OfficialClient)(nil)
