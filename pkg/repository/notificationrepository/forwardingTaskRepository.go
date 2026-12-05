// SPDX-FileCopyrightText: 2026 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package notificationrepository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/greenbone/opensight-golang-libraries/pkg/notifications"
	"github.com/greenbone/opensight-notification-service/pkg/helper"
	"github.com/greenbone/opensight-notification-service/pkg/models"
	"github.com/jmoiron/sqlx"
)

const (
	forwardingTasksTable = "notification_service.forwarding_tasks"

	createForwardingTaskQuery = `INSERT INTO ` + forwardingTasksTable + `
		(notification_id, channel_id, channel_type, channel_name, recipient, next_attempt_at)
		VALUES (:notification_id, :channel_id, :channel_type, :channel_name, :recipient, :next_attempt_at)
		ON CONFLICT (notification_id, channel_id, recipient) DO NOTHING`

	getDueForwardingTasksQuery = `SELECT
			t.id, t.notification_id, t.channel_id, t.channel_type, t.channel_name, t.recipient,
			t.status, t.attempts, t.last_error, t.next_attempt_at,
			n.origin, n.origin_class, n.origin_resource_id, n."timestamp", n.title, n.detail, n.level, n.custom_fields
		FROM ` + forwardingTasksTable + ` t
		JOIN ` + notificationsTable + ` n ON n.id = t.notification_id
		WHERE t.status = '` + string(models.ForwardingTaskStatusPending) + `' AND t.next_attempt_at <= $1
		ORDER BY t.next_attempt_at
		LIMIT $2`

	markForwardingTaskDoneQuery = `UPDATE ` + forwardingTasksTable + `
		SET status = '` + string(models.ForwardingTaskStatusDone) + `', updated_at = now()
		WHERE id = $1 AND status = '` + string(models.ForwardingTaskStatusPending) + `'`

	rescheduleForwardingTaskQuery = `UPDATE ` + forwardingTasksTable + `
		SET attempts = $2, next_attempt_at = $3, last_error = $4, updated_at = now()
		WHERE id = $1 AND status = '` + string(models.ForwardingTaskStatusPending) + `'`

	markForwardingTaskFailedQuery = `UPDATE ` + forwardingTasksTable + `
		SET status = '` + string(models.ForwardingTaskStatusFailed) + `', attempts = $2, last_error = $3, updated_at = now()
		WHERE id = $1 AND status = '` + string(models.ForwardingTaskStatusPending) + `'`
)

// ForwardingTaskRepository persists forwarding tasks so that pending forwards
// survive service restarts and are not executed more than once.
type ForwardingTaskRepository interface {
	// CreateForwardingTasks stores one pending task per action. Tasks which already
	// exist for the same notification, channel and recipient are skipped, so
	// duplicate submissions do not cause duplicate deliveries.
	CreateForwardingTasks(ctx context.Context, notificationId string, actions []models.Action) error
	// GetDueForwardingTasks returns pending tasks whose next attempt is due, oldest first.
	GetDueForwardingTasks(ctx context.Context, now time.Time, limit uint64) ([]models.ForwardingTask, error)
	// MarkForwardingTaskDone marks a task as successfully completed.
	MarkForwardingTaskDone(ctx context.Context, id string) error
	// RescheduleForwardingTask records a failed attempt and schedules the next one.
	RescheduleForwardingTask(ctx context.Context, id string, attempts int, nextAttemptAt time.Time, lastError string) error
	// MarkForwardingTaskFailed marks a task as finally failed (no more retries).
	MarkForwardingTaskFailed(ctx context.Context, id string, attempts int, lastError string) error
}

type forwardingTaskRepository struct {
	client *sqlx.DB
}

func NewForwardingTaskRepository(db *sqlx.DB) (ForwardingTaskRepository, error) {
	if db == nil {
		return nil, errors.New("nil db reference")
	}
	return &forwardingTaskRepository{client: db}, nil
}

func (r *forwardingTaskRepository) CreateForwardingTasks(
	ctx context.Context,
	notificationId string,
	actions []models.Action,
) error {
	if len(actions) == 0 {
		return nil
	}

	tx, err := r.client.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("could not begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareNamedContext(ctx, createForwardingTaskQuery)
	if err != nil {
		return fmt.Errorf("could not prepare sql statement: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, action := range actions {
		row := map[string]any{
			"notification_id": notificationId,
			"channel_id":      action.Channel.ID,
			"channel_type":    string(action.Channel.Type),
			"channel_name":    action.Channel.Name,
			"recipient":       action.Recipient,
			"next_attempt_at": time.Now(),
		}
		if _, err := stmt.ExecContext(ctx, row); err != nil {
			return fmt.Errorf("could not insert forwarding task into database: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("could not commit forwarding tasks: %w", err)
	}
	return nil
}

func (r *forwardingTaskRepository) GetDueForwardingTasks(
	ctx context.Context,
	now time.Time,
	limit uint64,
) ([]models.ForwardingTask, error) {
	var rows []forwardingTaskRow
	err := r.client.SelectContext(ctx, &rows, getDueForwardingTasksQuery, now, limit)
	if err != nil {
		return nil, fmt.Errorf("error getting due forwarding tasks from database: %w", err)
	}

	tasks := make([]models.ForwardingTask, 0, len(rows))
	for _, row := range rows {
		task, err := row.toModel()
		if err != nil {
			return nil, fmt.Errorf("failed to transform forwarding task db entry: %w", err)
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func (r *forwardingTaskRepository) MarkForwardingTaskDone(ctx context.Context, id string) error {
	if _, err := r.client.ExecContext(ctx, markForwardingTaskDoneQuery, id); err != nil {
		return fmt.Errorf("could not mark forwarding task as done: %w", err)
	}
	return nil
}

func (r *forwardingTaskRepository) RescheduleForwardingTask(
	ctx context.Context,
	id string,
	attempts int,
	nextAttemptAt time.Time,
	lastError string,
) error {
	if _, err := r.client.ExecContext(ctx, rescheduleForwardingTaskQuery, id, attempts, nextAttemptAt, lastError); err != nil {
		return fmt.Errorf("could not reschedule forwarding task: %w", err)
	}
	return nil
}

func (r *forwardingTaskRepository) MarkForwardingTaskFailed(ctx context.Context, id string, attempts int, lastError string) error {
	if _, err := r.client.ExecContext(ctx, markForwardingTaskFailedQuery, id, attempts, lastError); err != nil {
		return fmt.Errorf("could not mark forwarding task as failed: %w", err)
	}
	return nil
}

type forwardingTaskRow struct {
	Id             string    `db:"id"`
	NotificationId string    `db:"notification_id"`
	ChannelId      string    `db:"channel_id"`
	ChannelType    string    `db:"channel_type"`
	ChannelName    string    `db:"channel_name"`
	Recipient      string    `db:"recipient"`
	Status         string    `db:"status"`
	Attempts       int       `db:"attempts"`
	LastError      *string   `db:"last_error"`
	NextAttemptAt  time.Time `db:"next_attempt_at"`

	// joined notification fields
	Origin           string              `db:"origin"`
	OriginClass      string              `db:"origin_class"`
	OriginResourceID *string             `db:"origin_resource_id"`
	Timestamp        string              `db:"timestamp"`
	Title            string              `db:"title"`
	Detail           string              `db:"detail"`
	Level            notifications.Level `db:"level"`
	CustomFields     []byte              `db:"custom_fields"`
}

func (r *forwardingTaskRow) toModel() (models.ForwardingTask, error) {
	notification, err := (&notificationRow{
		Id:               r.NotificationId,
		Origin:           r.Origin,
		OriginClass:      r.OriginClass,
		OriginResourceID: r.OriginResourceID,
		Timestamp:        r.Timestamp,
		Title:            r.Title,
		Detail:           r.Detail,
		Level:            r.Level,
		CustomFields:     r.CustomFields,
	}).ToNotificationModel()
	if err != nil {
		return models.ForwardingTask{}, err
	}

	return models.ForwardingTask{
		Id:             r.Id,
		NotificationId: r.NotificationId,
		ChannelId:      r.ChannelId,
		ChannelType:    models.ChannelType(r.ChannelType),
		ChannelName:    r.ChannelName,
		Recipient:      r.Recipient,
		Status:         models.ForwardingTaskStatus(r.Status),
		Attempts:       r.Attempts,
		LastError:      helper.SafeDereference(r.LastError),
		NextAttemptAt:  r.NextAttemptAt,
		Notification:   notification,
	}, nil
}
