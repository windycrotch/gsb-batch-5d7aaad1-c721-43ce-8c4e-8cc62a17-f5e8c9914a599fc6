// SPDX-FileCopyrightText: 2024 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package notificationservice

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/greenbone/opensight-golang-libraries/pkg/notifications"
	"github.com/greenbone/opensight-notification-service/pkg/models"
	"github.com/greenbone/opensight-notification-service/pkg/services/notificationservice/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// fakeForwardingTaskStore is an in-memory implementation of ForwardingTaskRepository
// which mimics the persistence semantics of the real repository (deduplication,
// status transitions, due time filtering) for service tests.
type fakeForwardingTaskStore struct {
	mu            sync.Mutex
	tasks         map[string]models.ForwardingTask
	notifications map[string]models.Notification
	nextId        int
	createCalls   int
	getDueCalls   int
	// createErr is returned by the next CreateForwardingTasks call after the tasks
	// were persisted, simulating a crash after the commit (client retries afterwards)
	createErr error
}

func newFakeForwardingTaskStore() *fakeForwardingTaskStore {
	return &fakeForwardingTaskStore{
		tasks:         map[string]models.ForwardingTask{},
		notifications: map[string]models.Notification{},
	}
}

func (f *fakeForwardingTaskStore) addNotification(notification models.Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifications[notification.Id] = notification
}

// addTask inserts a task directly, simulating tasks persisted by a previous run of the service
func (f *fakeForwardingTaskStore) addTask(task models.ForwardingTask) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if task.Id == "" {
		f.nextId++
		task.Id = fmt.Sprintf("task-%d", f.nextId)
	}
	f.tasks[task.Id] = task
}

func (f *fakeForwardingTaskStore) CreateForwardingTasks(
	_ context.Context,
	notificationId string,
	actions []models.Action,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++

	for _, action := range actions {
		duplicate := false
		for _, task := range f.tasks {
			if task.NotificationId == notificationId &&
				task.ChannelId == action.Channel.ID &&
				task.Recipient == action.Recipient {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		f.nextId++
		f.tasks[fmt.Sprintf("task-%d", f.nextId)] = models.ForwardingTask{
			Id:             fmt.Sprintf("task-%d", f.nextId),
			NotificationId: notificationId,
			ChannelId:      action.Channel.ID,
			ChannelType:    action.Channel.Type,
			ChannelName:    action.Channel.Name,
			Recipient:      action.Recipient,
			Status:         models.ForwardingTaskStatusPending,
			NextAttemptAt:  time.Now(),
		}
	}

	err := f.createErr
	f.createErr = nil
	return err
}

func (f *fakeForwardingTaskStore) GetDueForwardingTasks(
	_ context.Context,
	now time.Time,
	limit uint64,
) ([]models.ForwardingTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getDueCalls++

	var due []models.ForwardingTask
	for _, task := range f.tasks {
		if task.Status == models.ForwardingTaskStatusPending && !task.NextAttemptAt.After(now) {
			task.Notification = f.notifications[task.NotificationId]
			due = append(due, task)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].NextAttemptAt.Before(due[j].NextAttemptAt) })
	if uint64(len(due)) > limit {
		due = due[:limit]
	}
	return due, nil
}

func (f *fakeForwardingTaskStore) MarkForwardingTaskDone(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	task := f.tasks[id]
	task.Status = models.ForwardingTaskStatusDone
	f.tasks[id] = task
	return nil
}

func (f *fakeForwardingTaskStore) RescheduleForwardingTask(
	_ context.Context,
	id string,
	attempts int,
	nextAttemptAt time.Time,
	lastError string,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	task := f.tasks[id]
	task.Attempts = attempts
	task.NextAttemptAt = nextAttemptAt
	task.LastError = lastError
	f.tasks[id] = task
	return nil
}

func (f *fakeForwardingTaskStore) MarkForwardingTaskFailed(_ context.Context, id string, attempts int, lastError string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	task := f.tasks[id]
	task.Status = models.ForwardingTaskStatusFailed
	task.Attempts = attempts
	task.LastError = lastError
	f.tasks[id] = task
	return nil
}

func (f *fakeForwardingTaskStore) taskList() []models.ForwardingTask {
	f.mu.Lock()
	defer f.mu.Unlock()
	tasks := make([]models.ForwardingTask, 0, len(f.tasks))
	for _, task := range f.tasks {
		tasks = append(tasks, task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Id < tasks[j].Id })
	return tasks
}

func (f *fakeForwardingTaskStore) stats() (createCalls int, getDueCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createCalls, f.getDueCalls
}

func testNotification() models.Notification {
	return models.Notification{
		Id:          "notification-id-1",
		Origin:      "Test Origin",
		OriginClass: "/serviceID/origin1",
		Timestamp:   "2024-01-01T00:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	}
}

func testChannels() (mattermost, teams, mail models.NotificationChannel) {
	mattermost = models.NotificationChannel{
		Id:          "mattermost-channel-id",
		ChannelType: models.ChannelTypeMattermost,
		ChannelName: "Mattermost Channel",
		WebhookUrl:  new("https://mattermost.example.com/webhook"),
	}
	teams = models.NotificationChannel{
		Id:          "teams-channel-id",
		ChannelType: models.ChannelTypeTeams,
		ChannelName: "Teams Channel",
		WebhookUrl:  new("https://teams.example.com/webhook"),
	}
	mail = models.NotificationChannel{
		Id:          "mail-channel-id",
		ChannelType: models.ChannelTypeMail,
		ChannelName: "Mail Channel",
	}
	return
}

func actionsForChannels(channels ...models.NotificationChannel) []models.Action {
	actions := make([]models.Action, 0, len(channels))
	for _, channel := range channels {
		action := models.Action{
			Channel: models.ChannelReference{
				ID:   channel.Id,
				Name: channel.ChannelName,
				Type: channel.ChannelType,
			},
		}
		if channel.ChannelType == models.ChannelTypeMail {
			action.Recipient = "a@example.com"
		}
		actions = append(actions, action)
	}
	return actions
}

func shutdownService(t *testing.T, service NotificationService) {
	t.Helper()
	require.NoError(t, service.Shutdown(context.Background()))
}

func Test_NotificationService_CreateNotification_Failure(t *testing.T) {
	notification := testNotification()

	synctest.Test(t, func(t *testing.T) {
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t) // no config, any call to the rule service in this test would be wrong behavior
		forwardingTaskStore := newFakeForwardingTaskStore()

		// setup mock
		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(models.Notification{}, assert.AnError).Once()

		notificationService := NewNotificationService(
			mockNotificationRepo, ruleService, nil, nil, nil, nil, forwardingTaskStore)
		defer shutdownService(t, notificationService)

		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.Error(t, err)

		synctest.Wait()

		createCalls, _ := forwardingTaskStore.stats()
		assert.Equal(t, 0, createCalls, "no forwarding tasks must be created if storing the notification failed")
	})
}

func Test_NotificationService_CreateNotification_Forwarding(t *testing.T) {
	// Test verifies that for every matching action a persistent forwarding task is created
	// and the notification is forwarded to all channel types.
	// Additionally it verifies that failure in forwarding to one recipient/channel
	// does not affect other recipients/channels.

	synctest.Test(t, func(t *testing.T) {
		notification := testNotification()
		mattermostChannel, teamsChannel, mailChannel := testChannels()
		actions := actionsForChannels(mattermostChannel, teamsChannel, mailChannel)

		matchMailSubject := mock.MatchedBy(func(subject string) bool {
			return strings.Contains(subject, notification.Title)
		})
		matchMessage := mock.MatchedBy(func(message string) bool {
			return strings.Contains(message, notification.Title) && strings.Contains(message, notification.Detail)
		})

		// Setup mocks
		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t)
		channelService := mocks.NewNotificationChannelService(t)
		mailService := mocks.NewMailService(t)
		mattermostService := mocks.NewWebhookService(t)
		teamsService := mocks.NewWebhookService(t)
		forwardingTaskStore := newFakeForwardingTaskStore()
		forwardingTaskStore.addNotification(notification)

		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()
		ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(actions, nil)

		// Mock channel service calls - all three channels should be fetched
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, mattermostChannel.Id, mattermostChannel.ChannelType).
			Return(mattermostChannel, nil).Once()
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, teamsChannel.Id, teamsChannel.ChannelType).
			Return(teamsChannel, nil).Once()
		channelService.EXPECT().GetNotificationChannelByIdAndType(mock.Anything, mailChannel.Id, mailChannel.ChannelType).
			Return(mailChannel, nil).Once()

		// Mock forwarding services
		// Rule/Action 1 (Mattermost) - should succeed
		mattermostService.EXPECT().SendMessage(
			*mattermostChannel.WebhookUrl,
			matchMessage,
		).Return(nil).Once()

		// Rule/Action 2 (Teams) - fails sending, task stays pending and is rescheduled
		teamsService.EXPECT().SendMessage(
			*teamsChannel.WebhookUrl,
			matchMessage,
		).Return(assert.AnError).Once()

		// Rule/Action 3 (Mail) - should send despite rule 2 failing
		mailService.EXPECT().SendMail(
			mock.Anything,
			mailChannel,
			"a@example.com",
			matchMailSubject,
			notification.Detail,
		).Return(nil).Once()

		notificationService := NewNotificationService(
			mockNotificationRepo,
			ruleService,
			channelService,
			mailService,
			mattermostService,
			teamsService,
			forwardingTaskStore,
		)
		defer shutdownService(t, notificationService)

		// Create notification should succeed even though some forwarding attempts fail
		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.NoError(t, err)

		synctest.Wait()

		// one persistent task per action
		tasks := forwardingTaskStore.taskList()
		require.Len(t, tasks, len(actions))

		tasksByChannel := make(map[string]models.ForwardingTask, len(tasks))
		for _, task := range tasks {
			tasksByChannel[task.ChannelId] = task
			assert.Equal(t, notification.Id, task.NotificationId)
		}

		// successful sends are marked done
		assert.Equal(t, models.ForwardingTaskStatusDone, tasksByChannel[mattermostChannel.Id].Status)
		assert.Equal(t, models.ForwardingTaskStatusDone, tasksByChannel[mailChannel.Id].Status)
		assert.Equal(t, "a@example.com", tasksByChannel[mailChannel.Id].Recipient)

		// the failed send recorded the attempt and scheduled the next execution
		teamsTask := tasksByChannel[teamsChannel.Id]
		assert.Equal(t, models.ForwardingTaskStatusPending, teamsTask.Status)
		assert.Equal(t, 1, teamsTask.Attempts)
		assert.NotEmpty(t, teamsTask.LastError)
		assert.True(t, teamsTask.NextAttemptAt.After(time.Now()), "retry must be scheduled in the future")
	})
}

func Test_NotificationService_RetryLogic_MaxRetriesReached(t *testing.T) {
	t.Parallel()

	notification := testNotification()

	matchMessage := mock.MatchedBy(func(message string) bool {
		return strings.Contains(message, notification.Title) && strings.Contains(message, notification.Detail)
	})

	_, teamsChannel, _ := testChannels()

	tests := map[string]struct {
		processRuleFailures int
		actions             []models.Action
		mockConfig          func(
			t *testing.T,
			notificationRepo *mocks.NotificationRepository,
			channelService *mocks.NotificationChannelService,
			teamsService *mocks.WebhookService,
		)
	}{
		"ProcessRules is retried up to max retries": {
			processRuleFailures: maxRetries + 1,
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, teamsService *mocks.WebhookService) {
				// no more mock calls, as operation is aborted
			},
		},
		"Forwarding is retried up to max retries and then marked failed": {
			actions: actionsForChannels(teamsChannel),
			mockConfig: func(t *testing.T, notificationRepo *mocks.NotificationRepository, channelService *mocks.NotificationChannelService, teamsService *mocks.WebhookService) {
				channelService.EXPECT().GetNotificationChannelByIdAndType(
					mock.Anything,
					teamsChannel.Id,
					models.ChannelTypeTeams,
				).Return(teamsChannel, nil).Times(maxRetries + 1)

				teamsService.EXPECT().SendMessage(
					*teamsChannel.WebhookUrl,
					matchMessage,
				).Return(assert.AnError).Times(maxRetries + 1)
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				mockNotificationRepo := mocks.NewNotificationRepository(t)
				ruleService := mocks.NewRuleService(t)
				channelService := mocks.NewNotificationChannelService(t)
				teamsService := mocks.NewWebhookService(t)
				forwardingTaskStore := newFakeForwardingTaskStore()
				forwardingTaskStore.addNotification(notification)

				notificationService := NewNotificationService(
					mockNotificationRepo,
					ruleService,
					channelService,
					nil,
					nil,
					teamsService,
					forwardingTaskStore,
				)
				defer shutdownService(t, notificationService)

				mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()

				// after the maximum of retries a user facing error notification is created
				mockNotificationRepo.EXPECT().CreateNotification(
					mock.Anything,
					mock.MatchedBy(func(failureNotification models.Notification) bool {
						return failureNotification.Title == "Failed to forward notification \"Test Notification\"" &&
							strings.Contains(failureNotification.Detail, notification.Title) &&
							strings.Contains(failureNotification.Detail, notification.Timestamp) &&
							failureNotification.Level == notifications.LevelError
					}),
				).Return(models.Notification{}, nil).Once()

				if tt.processRuleFailures > 0 {
					ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(nil, assert.AnError).Times(tt.processRuleFailures)
				}
				if tt.processRuleFailures <= maxRetries {
					ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(tt.actions, nil)
				}

				if tt.mockConfig != nil {
					tt.mockConfig(t, mockNotificationRepo, channelService, teamsService)
				}

				// Create notification - this triggers initial send which will fail
				_, err := notificationService.CreateNotification(context.Background(), notification)
				require.NoError(t, err)

				// wait until all retries have been processed
				// note: use generous duration, failing with exponential backoff after max retries
				// takes roughly `baseDelayRetryForwarding*(2^(maxRetries+1)-1)`
				time.Sleep(baseDelayRetryForwarding*(1<<uint(maxRetries+1)-1) + 5*time.Hour)
				synctest.Wait()

				if tt.processRuleFailures > maxRetries {
					createCalls, _ := forwardingTaskStore.stats()
					assert.Equal(t, 0, createCalls, "no forwarding tasks must be created if rule processing never succeeds")
				} else {
					tasks := forwardingTaskStore.taskList()
					require.Len(t, tasks, 1)
					assert.Equal(t, models.ForwardingTaskStatusFailed, tasks[0].Status,
						"task must be marked as finally failed after max retries")
					assert.Equal(t, maxRetries+1, tasks[0].Attempts)
					assert.NotEmpty(t, tasks[0].LastError)
				}
			})
		})
	}
}

func Test_NotificationService_PendingTasksAreProcessedAfterRestart(t *testing.T) {
	// Test verifies that pending forwarding tasks which were persisted by a previous
	// run of the service are picked up and executed, while completed or finally
	// failed tasks are not sent again.
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		notification := testNotification()
		mattermostChannel, teamsChannel, _ := testChannels()

		matchMessage := mock.MatchedBy(func(message string) bool {
			return strings.Contains(message, notification.Title)
		})

		forwardingTaskStore := newFakeForwardingTaskStore()
		forwardingTaskStore.addNotification(notification)
		// pending task, as left over by a previous run (e.g. service was restarted)
		forwardingTaskStore.addTask(models.ForwardingTask{
			Id:             "pending-task",
			NotificationId: notification.Id,
			ChannelId:      teamsChannel.Id,
			ChannelType:    teamsChannel.ChannelType,
			ChannelName:    teamsChannel.ChannelName,
			Status:         models.ForwardingTaskStatusPending,
			Attempts:       2, // some attempts already happened before the restart
			NextAttemptAt:  time.Now(),
		})
		// already completed task, must not be sent again
		forwardingTaskStore.addTask(models.ForwardingTask{
			Id:             "done-task",
			NotificationId: notification.Id,
			ChannelId:      mattermostChannel.Id,
			ChannelType:    mattermostChannel.ChannelType,
			ChannelName:    mattermostChannel.ChannelName,
			Status:         models.ForwardingTaskStatusDone,
			NextAttemptAt:  time.Now(),
		})
		// finally failed task, must not be sent again
		forwardingTaskStore.addTask(models.ForwardingTask{
			Id:             "failed-task",
			NotificationId: notification.Id,
			ChannelId:      mattermostChannel.Id,
			ChannelType:    mattermostChannel.ChannelType,
			ChannelName:    mattermostChannel.ChannelName,
			Status:         models.ForwardingTaskStatusFailed,
			NextAttemptAt:  time.Now(),
		})

		channelService := mocks.NewNotificationChannelService(t)
		mattermostService := mocks.NewWebhookService(t) // must not be called
		teamsService := mocks.NewWebhookService(t)

		channelService.EXPECT().GetNotificationChannelByIdAndType(
			mock.Anything, teamsChannel.Id, teamsChannel.ChannelType,
		).Return(teamsChannel, nil).Once()
		teamsService.EXPECT().SendMessage(*teamsChannel.WebhookUrl, matchMessage).Return(nil).Once()

		notificationService := NewNotificationService(
			nil, nil, channelService, nil, mattermostService, teamsService, forwardingTaskStore,
		)
		defer shutdownService(t, notificationService)

		// wait for the worker to pick up the pending task
		time.Sleep(retryPollInterval * 2)
		synctest.Wait()

		tasks := forwardingTaskStore.taskList()
		statusById := make(map[string]models.ForwardingTaskStatus, len(tasks))
		for _, task := range tasks {
			statusById[task.Id] = task.Status
		}
		assert.Equal(t, models.ForwardingTaskStatusDone, statusById["pending-task"],
			"pending task from previous run must be processed")
		assert.Equal(t, models.ForwardingTaskStatusDone, statusById["done-task"])
		assert.Equal(t, models.ForwardingTaskStatusFailed, statusById["failed-task"])
	})
}

func Test_NotificationService_TaskCreationIsIdempotentOnRetry(t *testing.T) {
	// Test verifies that a retry of the task creation (e.g. after the service crashed
	// between persisting the tasks and continuing) does not create duplicate tasks
	// and the notification is only delivered once per channel and recipient.
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		notification := testNotification()
		_, teamsChannel, _ := testChannels()
		actions := actionsForChannels(teamsChannel)

		mockNotificationRepo := mocks.NewNotificationRepository(t)
		ruleService := mocks.NewRuleService(t)
		channelService := mocks.NewNotificationChannelService(t)
		teamsService := mocks.NewWebhookService(t)
		forwardingTaskStore := newFakeForwardingTaskStore()
		forwardingTaskStore.addNotification(notification)
		// the first attempt persists the tasks but reports a failure (crash after commit),
		// so the creation is retried and must not create duplicates
		forwardingTaskStore.createErr = assert.AnError

		mockNotificationRepo.EXPECT().CreateNotification(mock.Anything, notification).Return(notification, nil).Once()
		ruleService.EXPECT().ProcessRules(mock.Anything, notification).Return(actions, nil)
		channelService.EXPECT().GetNotificationChannelByIdAndType(
			mock.Anything, teamsChannel.Id, teamsChannel.ChannelType,
		).Return(teamsChannel, nil).Once()
		teamsService.EXPECT().SendMessage(*teamsChannel.WebhookUrl, mock.Anything).Return(nil).Once()

		notificationService := NewNotificationService(
			mockNotificationRepo, ruleService, channelService, nil, nil, teamsService, forwardingTaskStore,
		)
		defer shutdownService(t, notificationService)

		_, err := notificationService.CreateNotification(context.Background(), notification)
		require.NoError(t, err)

		// wait for the retry of the task creation (base delay of rule processing retries)
		time.Sleep(baseDelayRetryRuleProcessing * 2)
		synctest.Wait()

		createCalls, _ := forwardingTaskStore.stats()
		assert.Equal(t, 2, createCalls, "task creation should have been retried after the failure")

		tasks := forwardingTaskStore.taskList()
		require.Len(t, tasks, 1, "duplicate submissions must not create duplicate tasks")
		assert.Equal(t, models.ForwardingTaskStatusDone, tasks[0].Status)
	})
}

func Test_NotificationService_NoDuplicateSendWhileInFlight(t *testing.T) {
	// Test verifies that a task whose send attempt is still running (longer than the
	// poll interval) is not claimed again and delivered a second time.
	t.Parallel()

	notification := testNotification()
	_, teamsChannel, _ := testChannels()

	forwardingTaskStore := newFakeForwardingTaskStore()
	forwardingTaskStore.addNotification(notification)
	forwardingTaskStore.addTask(models.ForwardingTask{
		Id:             "slow-task",
		NotificationId: notification.Id,
		ChannelId:      teamsChannel.Id,
		ChannelType:    teamsChannel.ChannelType,
		ChannelName:    teamsChannel.ChannelName,
		Status:         models.ForwardingTaskStatusPending,
		NextAttemptAt:  time.Now(),
	})

	channelService := mocks.NewNotificationChannelService(t)
	teamsService := mocks.NewWebhookService(t)

	var sendCount atomic.Int32
	sendStarted := make(chan struct{})
	releaseSend := make(chan struct{})
	channelService.EXPECT().GetNotificationChannelByIdAndType(
		mock.Anything, teamsChannel.Id, teamsChannel.ChannelType,
	).Return(teamsChannel, nil)
	teamsService.EXPECT().SendMessage(*teamsChannel.WebhookUrl, mock.Anything).
		RunAndReturn(func(string, string) error {
			sendCount.Add(1)
			close(sendStarted)
			<-releaseSend // block until the test allows the send to finish
			return nil
		}).Once()

	notificationSvc := NewNotificationService(
		nil, nil, channelService, nil, nil, teamsService, forwardingTaskStore,
	)
	service := notificationSvc.(*notificationService)

	service.processDueTasks()
	select {
	case <-sendStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("send was not started")
	}

	// while the send is still running, further polls must not claim the task again
	service.processDueTasks()
	service.processDueTasks()
	assert.Equal(t, int32(1), sendCount.Load(), "task must not be sent twice while in flight")

	close(releaseSend)
	shutdownService(t, notificationSvc)

	tasks := forwardingTaskStore.taskList()
	require.Len(t, tasks, 1)
	assert.Equal(t, models.ForwardingTaskStatusDone, tasks[0].Status)
}

func Test_NotificationService_Shutdown(t *testing.T) {
	// Test verifies that Shutdown stops claiming new tasks and waits for in-flight
	// sends to finish, so that their result is still persisted.
	t.Parallel()

	notification := testNotification()
	_, teamsChannel, _ := testChannels()

	forwardingTaskStore := newFakeForwardingTaskStore()
	forwardingTaskStore.addNotification(notification)
	forwardingTaskStore.addTask(models.ForwardingTask{
		Id:             "in-flight-task",
		NotificationId: notification.Id,
		ChannelId:      teamsChannel.Id,
		ChannelType:    teamsChannel.ChannelType,
		ChannelName:    teamsChannel.ChannelName,
		Status:         models.ForwardingTaskStatusPending,
		NextAttemptAt:  time.Now(),
	})

	channelService := mocks.NewNotificationChannelService(t)
	teamsService := mocks.NewWebhookService(t)

	sendStarted := make(chan struct{})
	releaseSend := make(chan struct{})
	channelService.EXPECT().GetNotificationChannelByIdAndType(
		mock.Anything, teamsChannel.Id, teamsChannel.ChannelType,
	).Return(teamsChannel, nil).Once()
	teamsService.EXPECT().SendMessage(*teamsChannel.WebhookUrl, mock.Anything).
		RunAndReturn(func(string, string) error {
			close(sendStarted)
			<-releaseSend // block until the test allows the send to finish
			return nil
		}).Once()

	notificationSvc := NewNotificationService(
		nil, nil, channelService, nil, nil, teamsService, forwardingTaskStore,
	)
	service := notificationSvc.(*notificationService)
	service.triggerWorker() // process the pending task immediately

	select {
	case <-sendStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("send was not started")
	}

	// shutdown with a short timeout must fail while a send is in flight
	shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := notificationSvc.Shutdown(shortCtx)
	require.Error(t, err, "shutdown must time out while a send is in flight")

	// after the send is released, shutdown must succeed and the result must be persisted
	close(releaseSend)
	require.NoError(t, notificationSvc.Shutdown(context.Background()))

	tasks := forwardingTaskStore.taskList()
	require.Len(t, tasks, 1)
	assert.Equal(t, models.ForwardingTaskStatusDone, tasks[0].Status,
		"result of the in-flight send must be persisted during shutdown")

	// no new tasks are claimed after shutdown: a newly added pending task must not be sent
	forwardingTaskStore.addTask(models.ForwardingTask{
		Id:             "late-task",
		NotificationId: notification.Id,
		ChannelId:      teamsChannel.Id,
		ChannelType:    teamsChannel.ChannelType,
		ChannelName:    teamsChannel.ChannelName,
		Status:         models.ForwardingTaskStatusPending,
		NextAttemptAt:  time.Now(),
	})
	service.triggerWorker()   // worker has stopped, this is a no-op
	service.processDueTasks() // even a direct call must not execute the task
	time.Sleep(50 * time.Millisecond)

	tasks = forwardingTaskStore.taskList()
	require.Len(t, tasks, 2)
	statusById := map[string]models.ForwardingTaskStatus{}
	for _, task := range tasks {
		statusById[task.Id] = task.Status
	}
	assert.Equal(t, models.ForwardingTaskStatusDone, statusById["in-flight-task"])
	assert.Equal(t, models.ForwardingTaskStatusPending, statusById["late-task"],
		"tasks must not be claimed after shutdown")
}
