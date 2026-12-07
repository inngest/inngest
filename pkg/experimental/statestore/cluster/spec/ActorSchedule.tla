---------------------------- MODULE ActorSchedule ----------------------------
(*
 * the events and the table log of one recorded replica trace.  the test in
 * actor_conformance_test.go writes its own copy of this module next to a copy
 * of ReplicaActorTrace.tla before it runs everystate conform.  this copy is
 * empty.
 *)
Events == <<>>
Rows == <<[t |-> 1, p |-> "me"]>>
=============================================================================
