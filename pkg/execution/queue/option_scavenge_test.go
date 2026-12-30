package queue

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScavengePeekSizeForQueue(t *testing.T) {
	o := QueueOptions{scavengePeekSizes: map[string]int64{KindCron: 1000, "cron:prod:7": 50}}
	for _, tc := range []struct {
		queueName string
		want      int64
	}{
		{queueName: KindCron, want: 1000},
		{queueName: "cron:prod:5", want: 1000},
		{queueName: "cron:nonprod:0", want: 1000},
		{queueName: "cron:prod:7", want: 50}, // exact match wins over prefix
		{queueName: KindCronSync, want: ScavengeConcurrencyQueuePeekSize},
		{queueName: KindCronHealthCheck, want: ScavengeConcurrencyQueuePeekSize},
		{queueName: "cronx:prod:5", want: ScavengeConcurrencyQueuePeekSize},
		{queueName: KindDebounce, want: ScavengeConcurrencyQueuePeekSize},
		{queueName: "8b41eb40-d8bc-4df1-9e4e-e124c18f5f88", want: ScavengeConcurrencyQueuePeekSize},
		{queueName: "{q:v1}:partition:cron", want: ScavengeConcurrencyQueuePeekSize},
		{queueName: "", want: ScavengeConcurrencyQueuePeekSize},
	} {
		t.Run(tc.queueName, func(t *testing.T) {
			require.Equal(t, tc.want, o.ScavengePeekSizeForQueue(tc.queueName))
		})
	}
}
