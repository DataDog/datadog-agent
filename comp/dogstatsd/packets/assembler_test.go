// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packets

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// copy of aggregator.MetricSamplePoolBatchSize to avoid cycling import
const sampleBatchSize = 32

func buildPacketAssembler(t testing.TB, telemetryStore *TelemetryStore) (*Assembler, chan Packets) {
	out := make(chan Packets, 16)
	psb := NewBuffer(1, 1*time.Hour, out, "", telemetryStore)
	pp := NewPool(configmock.New(t), sampleBatchSize, telemetryStore)
	pb := NewAssembler(100*time.Millisecond, psb, NewPoolManager[Packet](pp), UDP)
	return pb, out
}

func generateRandomPacket(size uint) []byte {
	garbage := make([]byte, size)
	j := 0
	for i := range garbage {
		garbage[i] = byte(65 + j)
		j++
		if j > 25 {
			j = 0
		}
	}
	return garbage
}

func TestPacketBufferTimeout(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message := []byte("test")

	pb.AddMessage(message)

	packets := <-out
	assert.Len(t, packets, 1)
	assert.Equal(t, message, packets[0].Contents)
}

func TestPacketBufferMerge(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message1 := []byte("test1")
	message2 := []byte("test2")

	pb.AddMessage(message1)
	pb.AddMessage(message2)

	packets := <-out
	assert.Len(t, packets, 1)
	assert.Equal(t, []byte("test1\ntest2"), packets[0].Contents)
}

func TestPacketBufferMergeMaxSize(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message1 := []byte("12345678")
	message2 := []byte("1234567")

	pb.AddMessage(message1)
	pb.AddMessage(message2)

	packets := <-out
	assert.Len(t, packets, 1)
	assert.Equal(t, []byte("12345678\n1234567"), packets[0].Contents)
}

func TestPacketBufferOverflow(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	// generate a message exactly of the size of the buffer of the packet assembler
	// to fill it completely
	message1 := generateRandomPacket(sampleBatchSize)
	message2 := []byte("12345678")

	pb.AddMessage(message1)
	pb.AddMessage(message2)

	packets1 := <-out
	packets2 := <-out
	assert.Len(t, packets1, 1)
	assert.Len(t, packets2, 1)
	assert.Equal(t, message1, packets1[0].Contents)
	assert.Equal(t, message2, packets2[0].Contents)
}

func TestPacketBufferMergePlusOverflow(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message1 := generateRandomPacket(sampleBatchSize / 2)
	message2 := generateRandomPacket((sampleBatchSize / 2) - 1)
	message3 := []byte("Z")

	pb.AddMessage(message1)
	pb.AddMessage(message2)
	pb.AddMessage(message3)

	packets1 := <-out
	packets2 := <-out
	assert.Len(t, packets1, 1)
	assert.Len(t, packets2, 1)
	assert.Equal(t, []byte(fmt.Sprintf("%s\n%s", message1, message2)), packets1[0].Contents)
	assert.Equal(t, []byte("Z"), packets2[0].Contents)
}

func TestPacketBufferEmpty(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message1 := []byte("")
	message2 := []byte("test2")

	pb.AddMessage(message1)
	pb.AddMessage(message2)

	packets := <-out
	assert.Len(t, packets, 1)
	assert.Equal(t, []byte("test2"), packets[0].Contents)
}

func TestPacketBufferHasCorrectSource(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message1 := []byte("test")

	pb.AddMessage(message1)

	packets := <-out
	assert.Equal(t, UDP, packets[0].Source)
}

func TestPacketBufferEmptySecond(t *testing.T) {
	telemetryComponent := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)
	pb, out := buildPacketAssembler(t, packetsTelemetryStore)
	message1 := []byte("test1")
	message2 := []byte("")

	pb.AddMessage(message1)
	pb.AddMessage(message2)

	packets := <-out
	assert.Len(t, packets, 1)
	assert.Equal(t, []byte("test1\n"), packets[0].Contents)
}

func BenchmarkBufferFlush(b *testing.B) {
	packet := generateRandomPacket(4)
	telemetryComponent := fxutil.Test[telemetry.Component](b, mocktelemetry.Module())
	packetsTelemetryStore := NewTelemetryStore(nil, telemetryComponent)

	for i := 0; i < b.N; i++ {
		pb, out := buildPacketAssembler(b, packetsTelemetryStore)

		for i := 0; i < 100; i++ {
			pb.AddMessage(packet)

			// let's empty the packets channel to make sure it is not blocking
			for len(out) > 0 {
				<-out
			}
		}
	}
}
