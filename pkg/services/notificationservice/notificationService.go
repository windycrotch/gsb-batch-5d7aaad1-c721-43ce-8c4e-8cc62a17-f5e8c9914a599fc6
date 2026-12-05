// SPDX-FileCopyrightText: 2024 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package notificationservice

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/greenbone/opensight-golang-libraries/pkg/logs"
	"github.com/greenbone/opensight-golang-libraries/pkg/notifications"
	"github.com/greenbone/opensight-golang-libraries/pkg/query"
	"github.com/greenbone/opensight-notification-service/pkg/models"
)

const (
	maxRetries                   = 10
	baseDelayRetryRuleProcessing = 10 * time.Second
	baseDelayRetryForwarding     = time.Minute
	retryPollInterval            = 5 * time.Second // interval to check for persisted forwarding tasks which are due
	dueTasksBatchSize            = 100             // maximum number of due forwarding tasks claimed per poll
)

// multipleNewlinesRegex matches 2 or more consecutive newlines
var multipleNewlinesRegex = regexp.MustCompile(`\n{2,}`)

type NotificationService interface {
	ListNotifications(
		ctx context.Context,
		resultSelector query.ResultSelector,
	) (notifications []models.Notification, totalResult uint64, err error)
	CreateNotification(
		ctx context.Context,
		notificationIn models.Notification,
	) (notification models.Notification, err error)
	// Shutdown stops claiming new forwarding tasks and waits until all currently
	// running send attempts have finished. It must be called before the database
	// connection is closed so that task state changes are still persisted.
	Shutdown(ctx context.Context) error
}

type NotificationRepository interface {
	ListNotifications(
		ctx context.Context,
		resultSelector query.ResultSelector,
	) (notifications []models.Notification, totalResult uint64, err error)
	CreateNotification(ctx context.Context, notification models.Notification) (models.Notification, error)
}

// ForwardingTaskRepository persists forwarding tasks so that pending forwards
// survive a service restart and are not delivered more than once.
type ForwardingTaskRepository interface {
	CreateForwardingTasks(ctx context.Context, notificationId string, actions []models.Action) error
	GetDueForwardingTasks(ctx context.Context, now time.Time, limit uint64) ([]models.ForwardingTask, error)
	MarkForwardingTaskDone(ctx context.Context, id string) error
	RescheduleForwardingTask(ctx context.Context, id string, attempts int, nextAttemptAt time.Time, lastError string) error
	MarkForwardingTaskFailed(ctx context.Context, id string, attempts int, lastError string) error
}

type RuleService interface {
	ProcessRules(ctx context.Context, notification models.Notification) ([]models.Action, error)
}

type NotificationChannelService interface {
	GetNotificationChannelByIdAndType(
		ctx context.Context,
		id string,
		channelType models.ChannelType,
	) (models.NotificationChannel, error)
}

type WebhookService interface {
	SendMessage(webhookUrl string, message string) error
}

type MailService interface {
	SendMail(
		ctx context.Context,
		channel models.NotificationChannel,
		recipient string,
		subject string,
		htmlBody string,
	) error
}

type notificationService struct {
	store               NotificationRepository
	forwardingTaskStore ForwardingTaskRepository
	ruleService         RuleService
	channelService      NotificationChannelService
	mailService         MailService
	mattermostService   WebhookService
	teamsService        WebhookService

	// lifecycleCtx is cancelled on Shutdown: the worker stops claiming new tasks
	// and the rule processing of new notifications is aborted.
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	workerWg        sync.WaitGroup // tracks the forwarding worker goroutine
	sendWg          sync.WaitGroup // tracks in-flight send attempts
	trigger         chan struct{}  // nudges the worker to look for due tasks immediately

	// inFlight tracks tasks which are currently being sent, so that a task is not
	// claimed again by the next poll while its send attempt is still running
	inFlightMu sync.Mutex
	inFlight   map[string]struct{}
}

func NewNotificationService(
	store NotificationRepository,
	ruleService RuleService,
	channelService NotificationChannelService,
	mailService MailService,
	mattermostService WebhookService,
	teamsService WebhookService,
	forwardingTaskStore ForwardingTaskRepository,
) NotificationService {

	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	service := &notificationService{
		store:               store,
		forwardingTaskStore: forwardingTaskStore,
		ruleService:         ruleService,
		channelService:      channelService,
		mailService:         mailService,
		mattermostService:   mattermostService,
		teamsService:        teamsService,
		lifecycleCtx:        lifecycleCtx,
		lifecycleCancel:     lifecycleCancel,
		trigger:             make(chan struct{}, 1),
		inFlight:            map[string]struct{}{},
	}

	service.workerWg.Add(1)
	go service.forwardingWorker()

	return service
}

// Shutdown stops the forwarding worker (no new tasks are claimed) and waits for
// in-flight send attempts to finish or ctx to expire.
func (s *notificationService) Shutdown(ctx context.Context) error {
	s.lifecycleCancel()

	done := make(chan struct{})
	go func() {
		s.workerWg.Wait() // worker must stop first, it is the only producer of send goroutines
		s.sendWg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for in-flight notification forwards to finish: %w", ctx.Err())
	}
}

func (s *notificationService) ListNotifications(
	ctx context.Context,
	resultSelector query.ResultSelector,
) (notifications []models.Notification, totalResult uint64, err error) {
	return s.store.ListNotifications(ctx, resultSelector)
}

func (s *notificationService) CreateNotification(
	ctx context.Context,
	notificationIn models.Notification,
) (models.Notification, error) {

	notification, err := s.store.CreateNotification(ctx, notificationIn)
	if err != nil {
		return models.Notification{}, fmt.Errorf("failed to store notification: %w", err)
	}

	// only process rules after notification was successfully stored, this avoids forwarding
	// the notification multiple times if the client retries creating notification
	go s.createForwardingTasksWithRetry(notification)

	return notification, nil
}

// createForwardingTasksWithRetry evaluates the rules for the notification and persists
// one forwarding task per matching action. Both steps are retried as a unit with
// exponential backoff; persisting is idempotent, so a retry after a partial failure
// does not create duplicate tasks.
func (s *notificationService) createForwardingTasksWithRetry(notification models.Notification) {
	ctx := s.lifecycleCtx
	attempt := 0
	for {
		err := s.createForwardingTasks(ctx, notification)
		if err == nil {
			return
		}
		if ctx.Err() != nil { // service is shutting down
			logs.Ctx(ctx).Err(err).Msg("aborting rule processing due to shutdown")
			return
		}
		logs.Ctx(ctx).Err(err).Int("attempt", attempt).Msg("failed to process rules")
		if attempt >= maxRetries {
			logs.Ctx(ctx).Error().Err(err).Int("attempt", attempt+1).Msg("Skip processing of rules after maximum of retries")

			_, err := s.store.CreateNotification(ctx, models.Notification{
				Origin: "Communication service",
				// OriginClass unset, no rules will be applied to this, so the value is not utilized
				Timestamp: time.Now().Format(time.RFC3339Nano),
				Title:     fmt.Sprintf("Failed to forward notification %q", notification.Title),
				Detail: fmt.Sprintf("Could not evaluate alert rules for notification %q from %s after %d retries. No more retries will be attempted for this notification, however you can see the notification in this view. Please check the service logs and contact support if the issue persists.",
					notification.Title, notification.Timestamp, maxRetries),
				Level: notifications.LevelError,
			})
			if err != nil { // we are out of options here, so just log
				logs.Ctx(ctx).Err(err).Msg("failed to create user facing notification for dropped message")
			}
			return
		}
		select {
		case <-time.After(exponentialBackoff(baseDelayRetryRuleProcessing, attempt)):
		case <-ctx.Done():
			return
		}
		attempt++
	}
}

// createForwardingTasks evaluates the rules and persists a pending forwarding task
// for every resulting action. The repository guarantees that the same notification
// is not forwarded twice to the same channel and recipient.
func (s *notificationService) createForwardingTasks(ctx context.Context, notification models.Notification) error {
	actions, err := s.ruleService.ProcessRules(ctx, notification)
	if err != nil {
		return fmt.Errorf("failed to process rules: %w", err)
	}

	if len(actions) == 0 {
		return nil
	}

	if err := s.forwardingTaskStore.CreateForwardingTasks(ctx, notification.Id, actions); err != nil {
		return fmt.Errorf("failed to persist forwarding tasks: %w", err)
	}

	s.triggerWorker()
	return nil
}

// triggerWorker nudges the forwarding worker to look for due tasks immediately
// instead of waiting for the next poll interval.
func (s *notificationService) triggerWorker() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// forwardingWorker periodically claims persisted forwarding tasks which are due and
// executes them. It stops claiming new tasks when the service is shut down; tasks
// which are still pending remain in the database and are picked up after a restart.
func (s *notificationService) forwardingWorker() {
	defer s.workerWg.Done()

	ticker := time.NewTicker(retryPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.lifecycleCtx.Done():
			return
		case <-ticker.C:
		case <-s.trigger:
		}
		s.processDueTasks()
	}
}

func (s *notificationService) processDueTasks() {
	ctx := s.lifecycleCtx

	tasks, err := s.forwardingTaskStore.GetDueForwardingTasks(ctx, time.Now(), dueTasksBatchSize)
	if err != nil {
		logs.Ctx(ctx).Err(err).Msg("failed to get due forwarding tasks")
		return
	}

	for _, task := range tasks {
		select {
		case <-ctx.Done(): // stop claiming new tasks, wait for in-flight sends via Shutdown
			return
		default:
		}
		if !s.claimTask(task.Id) {
			continue // send attempt for this task is already running
		}
		s.sendWg.Add(1)
		go func() {
			defer s.sendWg.Done()
			defer s.unclaimTask(task.Id)
			// decouple from the lifecycle context: a send which is already running
			// should finish during shutdown so that its result is still persisted
			s.executeForwardingTask(context.WithoutCancel(ctx), task)
		}()
	}
}

// claimTask marks a task as being sent. It returns false if the task is already in flight.
func (s *notificationService) claimTask(taskId string) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if _, ok := s.inFlight[taskId]; ok {
		return false
	}
	s.inFlight[taskId] = struct{}{}
	return true
}

func (s *notificationService) unclaimTask(taskId string) {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	delete(s.inFlight, taskId)
}

// executeForwardingTask sends the notification of the task to the configured channel.
// The result is persisted: success marks the task done, a failure records the attempt
// and schedules the next execution with exponential backoff, and once the maximum
// number of attempts is reached the task is marked as finally failed and a user
// facing error notification is created.
func (s *notificationService) executeForwardingTask(ctx context.Context, task models.ForwardingTask) {
	sendErr := s.sendToChannel(ctx, task)
	if sendErr == nil {
		if err := s.forwardingTaskStore.MarkForwardingTaskDone(ctx, task.Id); err != nil {
			logs.Ctx(ctx).Err(err).Str("task", task.Id).Msg("failed to mark forwarding task as done")
		}
		return
	}

	logs.Ctx(ctx).Err(sendErr).
		Str("task", task.Id).
		Str("channel", task.ChannelId).
		Str("channelName", task.ChannelName).
		Str("channelType", string(task.ChannelType)).
		Int("attempt", task.Attempts+1).
		Msg("failed to forward notification")

	attempts := task.Attempts + 1
	if attempts > maxRetries {
		if err := s.forwardingTaskStore.MarkForwardingTaskFailed(ctx, task.Id, attempts, sendErr.Error()); err != nil {
			logs.Ctx(ctx).Err(err).Str("task", task.Id).Msg("failed to mark forwarding task as failed")
		}
		s.createUserFacingFailureNotification(ctx, task)
		return
	}

	nextExecution := time.Now().Add(exponentialBackoff(baseDelayRetryForwarding, task.Attempts))
	if err := s.forwardingTaskStore.RescheduleForwardingTask(ctx, task.Id, attempts, nextExecution, sendErr.Error()); err != nil {
		logs.Ctx(ctx).Err(err).Str("task", task.Id).Msg("failed to reschedule forwarding task")
	}
}

// sendToChannel delivers the notification of the task via the channel referenced by the task.
func (s *notificationService) sendToChannel(ctx context.Context, task models.ForwardingTask) error {
	notification := task.Notification
	subject := createSubject(notification)
	body := notification.Detail

	channel, err := s.channelService.GetNotificationChannelByIdAndType(ctx, task.ChannelId, task.ChannelType)
	if err != nil {
		return fmt.Errorf("failed to get channel for forwarding notification: %w", err)
	}

	switch channelType := task.ChannelType; channelType {
	case models.ChannelTypeMail:
		if err := s.mailService.SendMail(ctx, channel, task.Recipient, subject, body); err != nil {
			return fmt.Errorf("failed to send mail: %w", err)
		}
	case models.ChannelTypeTeams:
		if err := s.teamsService.SendMessage(*channel.WebhookUrl, convertToMarkDownMessage(subject, body)); err != nil {
			return fmt.Errorf("failed to send teams message: %w", err)
		}
	case models.ChannelTypeMattermost:
		if err := s.mattermostService.SendMessage(*channel.WebhookUrl, convertToMarkDownMessage(subject, body)); err != nil {
			return fmt.Errorf("failed to send mattermost message: %w", err)
		}
	default:
		return fmt.Errorf("invalid channel type: %s, allowed are %v", channelType, models.AllowedChannels)
	}
	return nil
}

// createUserFacingFailureNotification informs the user about a finally failed forward.
func (s *notificationService) createUserFacingFailureNotification(ctx context.Context, task models.ForwardingTask) {
	_, err := s.store.CreateNotification(ctx, models.Notification{
		Origin: "Communication service",
		// OriginClass unset, no rules will be applied to this, so the value is not utilized
		Timestamp: time.Now().Format(time.RFC3339Nano),
		Title:     fmt.Sprintf("Failed to forward notification %q", task.Notification.Title),
		Detail: fmt.Sprintf("Notification %q from %s could not be forwarded to channel %s after %d retries. No more retries will be attempted for this notification, however you can see the notification in this view. Please check the channel configuration and availability if the issue persists.",
			task.Notification.Title, task.Notification.Timestamp, task.ChannelName, maxRetries),
		Level: notifications.LevelError,
	})
	if err != nil { // we are out of options here, so just log
		logs.Ctx(ctx).Err(err).Msg("failed to create user facing notification for dropped message")
	}
}

// exponentialBackoff calculates the backoff, retry count is 0-indexed.
func exponentialBackoff(baseDelay time.Duration, retryCount int) time.Duration {
	backoff := baseDelay * (1 << retryCount)                                 // Exponential backoff: baseDelay * 2^retryCount
	jitter := time.Duration(float64(backoff) * 0.2 * (0.5 - rand.Float64())) // Add jitter: +/-10% of the backoff
	return backoff + jitter
}

func createSubject(notification models.Notification) string {
	var icon string
	switch notification.Level {
	case notifications.LevelUrgent, notifications.LevelError:
		icon = "🔴"
	case notifications.LevelWarning:
		icon = "🟡"
	case notifications.LevelInfo:
		icon = "🔵"
	}

	subject := fmt.Sprintf("%s [%s]", notification.Title, notification.Origin)
	if icon != "" {
		subject = fmt.Sprintf("%s %s", icon, subject)
	}

	return subject
}

// convertToMarkDownMessage formats subject and body into valid markdown
// which is displayed well for both mattermost and teams
func convertToMarkDownMessage(subject, body string) string {
	const escapedNewlinePlaceholder = "\x00ESCAPED_NEWLINE\x00"
	const consecutiveNewlinesPlaceholder = "\x00CONSECUTIVE_NEWLINES\x00"

	// Temporarily replace escaped newlines (\\n) with a placeholder
	body = strings.ReplaceAll(body, `\\n`, escapedNewlinePlaceholder)
	// Convert unescaped literal \n strings to actual newlines
	body = strings.ReplaceAll(body, `\n`, "\n")
	// Protect all sequences of 2+ consecutive newlines by replacing each with a placeholder
	body = multipleNewlinesRegex.ReplaceAllStringFunc(body, func(match string) string {
		return strings.Repeat(consecutiveNewlinesPlaceholder, len(match))
	})
	// Now all remaining single newlines become double newlines
	body = strings.ReplaceAll(body, "\n", "\n\n")
	// Restore consecutive newlines (each placeholder back to a newline)
	body = strings.ReplaceAll(body, consecutiveNewlinesPlaceholder, "\n")
	// Restore escaped newlines as literal \n text
	body = strings.ReplaceAll(body, escapedNewlinePlaceholder, `\n`)

	markdownMessage := fmt.Sprintf("**%s**\n\n%s", subject, body)

	return markdownMessage
}
