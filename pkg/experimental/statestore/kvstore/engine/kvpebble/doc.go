// Package kvpebble is the kvengine.Engine that stores one shard in one Pebble
// database.
//
// Pebble's own WAL is off.  the shard's replicated WAL is the only log, so a
// crash loses every Apply after the last Flush.  each Apply writes the
// applied LSN in the same batch as its mutations, so the database on disk is
// always the result of every Apply up to the LSN it reports and none after
// it.  the caller replays the replicated WAL from that LSN.
package kvpebble
