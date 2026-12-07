package queue

const (
	// KindStart represents a queue state that the function state has been created but not started yet.
	// Essentially a status that represents the backlog.
	KindStart                  = "start"
	KindEdge                   = "edge"
	KindSleep                  = "sleep"
	KindPause                  = "pause"
	KindDebounce               = "debounce"
	KindScheduleBatch          = "schedule-batch"
	KindEdgeError              = "edge-error"               // KindEdgeError is used to indicate a final step error attempting a graceful save.
	KindPauseBlockFlush        = "pbf"                      // Flushes pauses from the buffer to blocks.
	KindJobPromote             = "jps"                      // job promotion service
	KindCancel                 = "cancel"                   // cancel signals eager cancellation of queue items
	KindFunctionPause          = "fp"                       // pause function
	KindFunctionUnpause        = "fup"                      // unpause function
	KindCronSync               = "cron-sync"                // updates sync schedules
	KindCron                   = "cron"                     // handles the actual cron workloads
	KindCronHealthCheck        = "cron-health-check"        // reconciles cron queues with fn configs from DB
	KindLatencyTrack           = "ltc"                      // latency tracking canary job
	KindLoopWake               = "loop-wake"                // a loop wake timer.  the payload is PayloadLoop.
	KindLoopTick               = "loop-tick"                // a loop tick timer.  the payload is PayloadLoop.
	KindLoopExpire             = "loop-expire"              // expires and cleans up a loop instance.  the payload is PayloadLoop.
	KindLoopInbox              = "loop-inbox"               // starts a loop run after an event goes into an inbox.  the payload is PayloadLoop.
	KindLoopSubscriptionExpire = "loop-subscription-expire" // removes a loop subscription at its ttl and starts a loop run.  the payload is PayloadLoop.
	KindFinalize               = "finalize"                 // finalizes a tracked run once no normal jobs remain
)
