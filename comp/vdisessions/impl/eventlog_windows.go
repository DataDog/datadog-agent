// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdisessionsimpl

import (
	"context"
	"encoding/xml"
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
	lastRecord func() uint64
	onFailure  func()
}

func (b resumeBookmark) Load() (string, error) {
	data, err := b.cacheBookmark.Load()
	if err != nil || (data == "" && (b.lastRecord() != 0 || persistentcache.Exists(bookmarkKey))) {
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
	return func(ctx context.Context, visit func([]byte) error, gap func(), progress streamProgress) {
		saver := cacheBookmark{}
		bookmark := evtbookmark.NewManager(evtbookmark.Config{API: api, Saver: saver, BookmarkFrequency: 1})
		defer bookmark.Close()
		delay := backoff.NewExponentialBackOff()
		delay.InitialInterval = time.Second
		delay.MaxInterval = time.Minute
		resumeAtOldest := false
		resume := resumeBookmark{API: api, cacheBookmark: saver, lastRecord: progress.lastRecord, onFailure: func() {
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
			err := readEvents(ctx, api, sub, bookmark, visit, func() error {
				lastRecord := progress.lastRecord()
				if !resumeAtOldest || lastRecord == 0 {
					return nil
				}
				reset, err := logIDsRewound(api, channel, lastRecord)
				if err != nil {
					return err
				}
				if reset {
					return progress.reset()
				}
				return nil
			}, func() {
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

// A low replayed ID is not a reset. Check the newest record in the unfiltered channel.
func logIDsRewound(api evtapi.API, channel string, lastRecord uint64) (bool, error) {
	result, err := api.EvtQuery(0, channel, "*", evtapi.EvtQueryChannelPath|evtapi.EvtQueryReverseDirection)
	if err != nil {
		return false, err
	}
	defer api.EvtClose(windows.Handle(result))
	var handles [1]evtapi.EventRecordHandle
	records, err := api.EvtNext(result, handles[:], 1, 1000)
	if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer evtapi.EvtCloseRecord(api, records[0])
	raw, err := api.EvtRenderEventXml(records[0])
	if err != nil {
		return false, err
	}
	var latest struct {
		ID uint64 `xml:"System>EventRecordID"`
	}
	if err := xml.Unmarshal([]byte(windows.UTF16ToString(raw)), &latest); err != nil || latest.ID == 0 {
		return false, errors.New("could not read newest Event Log record ID")
	}
	return latest.ID < lastRecord, nil
}

func readEvents(ctx context.Context, api evtapi.API, sub evtsubscribe.PullSubscription, bookmark evtbookmark.Manager, visit func([]byte) error, onStart func() error, onSuccess func()) error {
	if err := sub.Start(); err != nil {
		return err
	}
	defer sub.Stop()
	if err := onStart(); err != nil {
		return err
	}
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
