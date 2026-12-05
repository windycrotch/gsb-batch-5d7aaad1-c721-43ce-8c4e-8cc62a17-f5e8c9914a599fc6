// SPDX-FileCopyrightText: 2026 Greenbone AG <https://greenbone.net>
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package models

import "time"

// ForwardingTaskStatus describes the lifecycle state of a ForwardingTask.
type ForwardingTaskStatus string

const (
	// ForwardingTaskStatusPending means the task still needs to be (re)tried.
	ForwardingTaskStatusPending ForwardingTaskStatus = "pending"
	// ForwardingTaskStatusDone means the notification was forwarded successfully.
	ForwardingTaskStatusDone ForwardingTaskStatus = "done"
	// ForwardingTaskStatusFailed means the maximum number of attempts was reached
	// and the task will not be retried anymore.
	ForwardingTaskStatusFailed ForwardingTaskStatus = "failed"
)

// ForwardingTask is a persistent request to forward a notification to a channel/recipient.
// It is created when a notification matches a rule and is retried with backoff until it
// either succeeds or is marked as finally failed. Tasks are persisted so that pending
// forwards survive a service restart.
type ForwardingTask struct {
	Id             string               `json:"id" readonly:"true"`
	NotificationId string               `json:"notificationId"`
	ChannelId      string               `json:"channelId"`
	ChannelType    ChannelType          `json:"channelType"`
	ChannelName    string               `json:"channelName"`
	Recipient      string               `json:"recipient,omitempty"`
	Status         ForwardingTaskStatus `json:"status"`
	Attempts       int                  `json:"attempts"` // number of failed send attempts so far
	LastError      string               `json:"lastError,omitempty"`
	NextAttemptAt  time.Time            `json:"nextAttemptAt"`
	// Notification is the payload to forward, joined from the notifications table.
	Notification Notification `json:"-"`
}
