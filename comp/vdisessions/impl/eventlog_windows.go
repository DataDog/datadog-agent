// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdisessionsimpl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cenkalti/backoff/v7"
	"golang.org/x/sys/windows"

	"github.com/DataDog/datadog-agent/pkg/persistentcache"
	evtapi "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/api"
	winevtapi "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/api/windows"
	evtbookmark "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/bookmark"
	evtsubscribe "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/subscription"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

const bookmarkKey = "vdi_sessions:event_log_bookmark"

type cacheBookmark struct{}

func (cacheBookmark) Save(data string) error {
	return persistentcache.WriteAtomic(bookmarkKey, data)
}

func (cacheBookmark) Load() (string, error) {
	return persistentcache.Read(bookmarkKey)
}

// resumeBookmark reports load and parse failures before the subscription falls back to oldest.
type resumeBookmark struct {
	evtapi.API
	cacheBookmark
	onFailure func()
}

func (b resumeBookmark) Load() (string, error) {
	data, err := b.cacheBookmark.Load()
	if err != nil || (data == "" && persistentcache.Exists(bookmarkKey)) {
		b.onFailure()
	}
	return data, err
}

func (b resumeBookmark) EvtCreateBookmark(data string) (evtapi.EventBookmarkHandle, error) {
	handle, err := b.API.EvtCreateBookmark(data)
	if err != nil && data != "" {
		b.onFailure()
	}
	return handle, err
}

func localSessionEventLog() observationSource {
	provider := workspaces.LocalSessionManager
	query := fmt.Sprintf("*[System[Provider[@Name='%s'] and (EventID=21 or EventID=23 or EventID=24 or EventID=25)]]", provider)
	return eventLogSource(winevtapi.New(), provider+"/Operational", query)
}

func eventLogSource(api evtapi.API, channel, query string) observationSource {
	return func(ctx context.Context, visit func([]byte) error, gap func()) {
		saver := cacheBookmark{}
		bookmark := evtbookmark.NewManager(evtbookmark.Config{API: api, Saver: saver, BookmarkFrequency: 1})
		defer bookmark.Close()
		delay := backoff.NewExponentialBackOff()
		delay.InitialInterval = time.Second
		delay.MaxInterval = time.Minute
		resumeAtOldest := false
		resume := resumeBookmark{API: api, cacheBookmark: saver, onFailure: func() {
			gap()
			resumeAtOldest = true
		}}
		_, _ = backoff.Retry(ctx, func() (struct{}, error) {
			if ctx.Err() != nil {
				return struct{}{}, ctx.Err()
			}
			options := []evtsubscribe.PullSubscriptionOption{
				evtsubscribe.WithWindowsEventLogAPI(resume),
				evtsubscribe.WithStartMode("oldest"),
				evtsubscribe.WithSubscribeFlags(evtapi.EvtSubscribeStrict),
			}
			if !resumeAtOldest {
				options = append(options, evtsubscribe.WithBookmarkSaver(resume))
			}
			sub := evtsubscribe.NewPullSubscription(channel, query, options...)
			err := readEvents(ctx, api, sub, bookmark, visit, func() {
				resumeAtOldest = false
				delay.Reset()
			})
			if err != nil {
				gap()
				if errors.Is(err, windows.ERROR_NOT_FOUND) || errors.Is(err, windows.ERROR_EVT_QUERY_RESULT_STALE) ||
					errors.Is(err, windows.ERROR_EVT_QUERY_RESULT_INVALID_POSITION) {
					// Ignore the stale bookmark until a recovered record replaces it.
					resumeAtOldest = true
				}
			}
			return struct{}{}, err
		}, backoff.WithBackOff(delay), backoff.WithMaxElapsedTime(0))
	}
}

func readEvents(ctx context.Context, api evtapi.API, sub evtsubscribe.PullSubscription, bookmark evtbookmark.Manager, visit func([]byte) error, onSuccess func()) error {
	if err := sub.Start(); err != nil {
		return err
	}
	defer sub.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case records, ok := <-sub.GetEvents():
			if !ok {
				if err := sub.Error(); err != nil {
					return err
				}
				return errors.New("WorkSpaces Event Log subscription ended")
			}
			for _, record := range records {
				if ctx.Err() != nil {
					return nil
				}
				err := visitRecord(api, bookmark, record.EventRecordHandle, visit)
				if err != nil {
					return err
				}
				onSuccess()
			}
		}
	}
}

func visitRecord(api evtapi.API, bookmark evtbookmark.Manager, handle evtapi.EventRecordHandle, visit func([]byte) error) error {
	defer evtapi.EvtCloseRecord(api, handle)
	var raw []byte
	if xml, err := api.EvtRenderEventXml(handle); err == nil {
		raw = []byte(windows.UTF16ToString(xml))
	}
	if err := visit(raw); err != nil {
		return err
	}
	return bookmark.UpdateAndSave(handle)
}
