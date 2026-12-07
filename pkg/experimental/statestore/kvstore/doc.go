// Package kvstore is a replicated key-value table for hash-routed shards.
//
// a Table checks and orders writes on the primary, keeps records that are
// staged in the WAL but not yet applied in an overlay, and gives committed
// records to an Engine.  an Engine never sees an uncommitted record, so a
// truncate of the WAL only clears the overlay.
package kvstore
