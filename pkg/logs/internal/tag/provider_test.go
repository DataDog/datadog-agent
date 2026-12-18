// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package tag

import (
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/require"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

func TestProviderExpectedTags(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := configmock.New(t)
		clock := clock.NewMock()
		fakeTagger := taggerfxmock.SetupFakeTagger(t)

		oldStartTime := pkgconfigsetup.StartTime
		then := clock.Now()
		pkgconfigsetup.StartTime = then
		defer func() {
			pkgconfigsetup.StartTime = oldStartTime
		}()

		tags := []string{"tag1:value1", "tag2", "tag3"}
		m.SetInTest("tags", tags)
		defer m.SetInTest("tags", nil)

		m.SetInTest("logs_config.tagger_warmup_duration", 2)

		expectedTagsDuration := 5 * time.Second
		m.SetInTest("logs_config.expected_tags_duration", "5s")
		defer m.SetInTest("logs_config.expected_tags_duration", 0)

		p := newProviderWithClock(types.NewEntityID(types.ContainerID, "foo"), clock, fakeTagger)
		pp := p.(*provider)

		var tt []string
		// GetTags blocks for two (mock) seconds, so run it in a goroutine
		tagsChan := make(chan []string)
		go func() {
			tagsChan <- pp.GetTags()
		}()
		synctest.Wait() // GetTags is now sleeping for the warmup duration

		// Just before the warmup duration elapses, GetTags must still be asleep.
		clock.Add(1999 * time.Millisecond)
		select {
		case <-tagsChan:
			t.Fatal("tags arrived before warmup duration elapsed!")
		default:
		}

		// Once the warmup duration elapses, GetTags unblocks.
		clock.Add(1 * time.Millisecond)
		tt = <-tagsChan

		sort.Strings(tags)
		sort.Strings(tt)
		require.Equal(t, tags, tt)

		// let the deadline expire
		clock.Add(expectedTagsDuration)

		// tags are now empty
		require.Empty(t, pp.GetTags())

	})
}
