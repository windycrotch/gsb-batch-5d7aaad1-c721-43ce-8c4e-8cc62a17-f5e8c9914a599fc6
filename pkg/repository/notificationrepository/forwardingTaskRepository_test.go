// SPDX-FileCopyrightText: 2026 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package notificationrepository

import (
	"context"
	"testing"
	"time"

	"github.com/greenbone/opensight-golang-libraries/pkg/notifications"
	"github.com/greenbone/opensight-notification-service/pkg/models"
	"github.com/greenbone/opensight-notification-service/pkg/pgtesting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createTestNotification(t *testing.T, ctx context.Context, repo NotificationRepository) models.Notification {
	t.Helper()
	notification, err := repo.CreateNotification(ctx, models.Notification{
		Origin:      "test",
		OriginClass: "vi/test",
		Timestamp:   "2024-10-10T10:00:00Z",
		Title:       "Test Notification",
		Detail:      "This is a test notification",
		Level:       notifications.LevelInfo,
	})
	require.NoError(t, err)
	require.NotEmpty(t, notification.Id)
	return notification
}

func testActions() []models.Action {
	return []models.Action{
		{
			Channel: models.ChannelReference{
				ID:   "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
				Name: "Mail Channel",
				Type: models.ChannelTypeMail,
			},
			Recipient: "a@example.com",
		},
		{
			Channel: models.ChannelReference{
				ID:   "b0eebc99-9c0b-4ef8-bb6d-6bb9bd380a22",
				Name: "Teams Channel",
				Type: models.ChannelTypeTeams,
			},
		},
	}
}

func Test_ForwardingTaskRepository_CreateAndGetDue(t *testing.T) {
	ctx := context.Background()
	db := pgtesting.NewDB(t)
	notificationRepo, err := NewNotificationRepository(db)
	require.NoError(t, err)
	repo, err := NewForwardingTaskRepository(db)
	require.NoError(t, err)

	notification := createTestNotification(t, ctx, notificationRepo)
	actions := testActions()

	err = repo.CreateForwardingTasks(ctx, notification.Id, actions)
	require.NoError(t, err)

	tasks, err := repo.GetDueForwardingTasks(ctx, time.Now().Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, tasks, len(actions))

	byChannel := make(map[string]models.ForwardingTask, len(tasks))
	for _, task := range tasks {
		byChannel[task.ChannelId] = task
		require.NotEmpty(t, task.Id)
		assert.Equal(t, notification.Id, task.NotificationId)
		assert.Equal(t, models.ForwardingTaskStatusPending, task.Status)
		assert.Equal(t, 0, task.Attempts)
		assert.False(t, task.NextAttemptAt.IsZero())
		// notification payload is joined for sending
		assert.Equal(t, notification.Title, task.Notification.Title)
		assert.Equal(t, notification.Detail, task.Notification.Detail)
	}

	mailTask := byChannel[actions[0].Channel.ID]
	assert.Equal(t, models.ChannelTypeMail, mailTask.ChannelType)
	assert.Equal(t, "Mail Channel", mailTask.ChannelName)
	assert.Equal(t, "a@example.com", mailTask.Recipient)

	teamsTask := byChannel[actions[1].Channel.ID]
	assert.Equal(t, models.ChannelTypeTeams, teamsTask.ChannelType)
	assert.Equal(t, "", teamsTask.Recipient)
}

func Test_ForwardingTaskRepository_CreateIsIdempotent(t *testing.T) {
	// the same notification must not be forwarded twice to the same channel and recipient,
	// even if tasks are created repeatedly (e.g. duplicate submission or retry)
	ctx := context.Background()
	db := pgtesting.NewDB(t)
	notificationRepo, err := NewNotificationRepository(db)
	require.NoError(t, err)
	repo, err := NewForwardingTaskRepository(db)
	require.NoError(t, err)

	notification := createTestNotification(t, ctx, notificationRepo)
	actions := testActions()

	err = repo.CreateForwardingTasks(ctx, notification.Id, actions)
	require.NoError(t, err)
	// duplicate submission of the same actions for the same notification
	err = repo.CreateForwardingTasks(ctx, notification.Id, actions)
	require.NoError(t, err)

	tasks, err := repo.GetDueForwardingTasks(ctx, time.Now().Add(time.Second), 10)
	require.NoError(t, err)
	assert.Len(t, tasks, len(actions), "duplicate submissions must not create duplicate tasks")

	// a different recipient for the same channel is a distinct task
	err = repo.CreateForwardingTasks(ctx, notification.Id, []models.Action{{
		Channel:   actions[0].Channel,
		Recipient: "other@example.com",
	}})
	require.NoError(t, err)

	tasks, err = repo.GetDueForwardingTasks(ctx, time.Now().Add(time.Second), 10)
	require.NoError(t, err)
	assert.Len(t, tasks, len(actions)+1)
}

func Test_ForwardingTaskRepository_Lifecycle(t *testing.T) {
	// covers the retry lifecycle: a failed attempt is rescheduled with attempt count
	// and next execution time, a finally failed or completed task is not returned anymore
	ctx := context.Background()
	db := pgtesting.NewDB(t)
	notificationRepo, err := NewNotificationRepository(db)
	require.NoError(t, err)
	repo, err := NewForwardingTaskRepository(db)
	require.NoError(t, err)

	notification := createTestNotification(t, ctx, notificationRepo)
	err = repo.CreateForwardingTasks(ctx, notification.Id, testActions())
	require.NoError(t, err)

	now := time.Now()
	tasks, err := repo.GetDueForwardingTasks(ctx, now.Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	retryTask := tasks[0]
	doneTask := tasks[1]

	// failed attempt: record attempt count and next execution time
	nextAttempt := now.Add(time.Hour)
	err = repo.RescheduleForwardingTask(ctx, retryTask.Id, 1, nextAttempt, "send failed")
	require.NoError(t, err)

	// not due yet
	tasks, err = repo.GetDueForwardingTasks(ctx, now.Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, doneTask.Id, tasks[0].Id)

	// due again after the backoff elapsed, attempt count and error are retained
	tasks, err = repo.GetDueForwardingTasks(ctx, now.Add(2*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	rescheduled := tasks[1]
	if tasks[0].Id == retryTask.Id {
		rescheduled = tasks[0]
	}
	assert.Equal(t, retryTask.Id, rescheduled.Id)
	assert.Equal(t, 1, rescheduled.Attempts)
	assert.Equal(t, "send failed", rescheduled.LastError)
	assert.WithinDuration(t, nextAttempt, rescheduled.NextAttemptAt, time.Second)

	// successful send: task is completed and not returned anymore
	err = repo.MarkForwardingTaskDone(ctx, doneTask.Id)
	require.NoError(t, err)

	tasks, err = repo.GetDueForwardingTasks(ctx, now.Add(2*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, retryTask.Id, tasks[0].Id)

	// final failure: task is not returned anymore
	err = repo.MarkForwardingTaskFailed(ctx, retryTask.Id, 2, "gave up")
	require.NoError(t, err)

	tasks, err = repo.GetDueForwardingTasks(ctx, now.Add(2*time.Hour), 10)
	require.NoError(t, err)
	assert.Empty(t, tasks)
}

func Test_ForwardingTaskRepository_PendingTasksSurviveReconnection(t *testing.T) {
	// simulates a service restart: a new repository instance on the same database
	// must still see the pending tasks, completed and failed tasks must not reappear
	ctx := context.Background()
	db := pgtesting.NewDB(t)
	notificationRepo, err := NewNotificationRepository(db)
	require.NoError(t, err)
	repo, err := NewForwardingTaskRepository(db)
	require.NoError(t, err)

	notification := createTestNotification(t, ctx, notificationRepo)
	err = repo.CreateForwardingTasks(ctx, notification.Id, testActions())
	require.NoError(t, err)

	tasks, err := repo.GetDueForwardingTasks(ctx, time.Now().Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, tasks, 2)
	err = repo.MarkForwardingTaskDone(ctx, tasks[0].Id)
	require.NoError(t, err)
	err = repo.MarkForwardingTaskFailed(ctx, tasks[1].Id, 1, "gave up")
	require.NoError(t, err)

	// one more task which is still pending when the "restart" happens
	err = repo.CreateForwardingTasks(ctx, notification.Id, []models.Action{{
		Channel: models.ChannelReference{
			ID:   "c0eebc99-9c0b-4ef8-bb6d-6bb9bd380a33",
			Name: "Mattermost Channel",
			Type: models.ChannelTypeMattermost,
		},
	}})
	require.NoError(t, err)

	// "restart": new repository instance on the same database
	repoAfterRestart, err := NewForwardingTaskRepository(db)
	require.NoError(t, err)

	tasks, err = repoAfterRestart.GetDueForwardingTasks(ctx, time.Now().Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1, "only the pending task must be picked up after a restart")
	assert.Equal(t, "c0eebc99-9c0b-4ef8-bb6d-6bb9bd380a33", tasks[0].ChannelId)
	assert.Equal(t, notification.Title, tasks[0].Notification.Title)
}
