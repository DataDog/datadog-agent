// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package lifecycleevents

import (
	"fmt"
	"time"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// Submit uses a non-blocking enqueue to the Event Management input queue.
// The shared forwarder can block on its diagnostic receiver before enqueueing.
// Keep live callers off the Windows logon path.
func Submit(fwd eventplatform.Forwarder, host, product string, ev Event) error {
	body, err := BuildPayload(host, product, ev)
	if err != nil {
		return fmt.Errorf("build VDI lifecycle event: %w", err)
	}
	msg := message.NewMessage(body, nil, "", time.Now().UnixNano())
	if err := fwd.SendEventPlatformEvent(msg, eventplatform.EventTypeEventManagement); err != nil {
		return fmt.Errorf("enqueue VDI lifecycle event: %w", err)
	}
	return nil
}
