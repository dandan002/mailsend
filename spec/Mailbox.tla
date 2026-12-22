------------------------------ MODULE Mailbox ------------------------------
(* An agent reading its mail by asking for what's after the last it saw, and *)
(* waiting when there's nothing (store.saveOne, api.await, api.hub).         *)
EXTENDS Naturals, FiniteSets
CONSTANTS Writers,        \* each saves one email
          MaxDrops,       \* how often the database's notifications may be cut off
          Lock,           \* FALSE: numbers given out without the per-agent lock
          SubscribeFirst  \* FALSE: look for mail, then start listening

None == 0
VARIABLES next, w,        \* the next number; each writer: [at, n]
          committed,      \* the numbers of saved mail
          link, drops,    \* whether notifications are getting through
          reader, after, seen, snap, listening, signal
vars == <<next, w, committed, link, drops, reader, after, seen, snap, listening, signal>>

Init == /\ next = 1 /\ w = [x \in Writers |-> [at |-> "start", n |-> None]]
        /\ committed = {} /\ link = TRUE /\ drops = 0
        /\ reader = "begin" /\ after = 0 /\ seen = {} /\ snap = {} /\ listening = FALSE /\ signal = FALSE

LockFree == \A x \in Writers : w[x].at # "numbered"
Number(x) == /\ w[x].at = "start" /\ (Lock => LockFree)
             /\ w' = [w EXCEPT ![x] = [at |-> "numbered", n |-> next]] /\ next' = next + 1
             /\ UNCHANGED <<committed, link, drops, reader, after, seen, snap, listening, signal>>
(* The notification goes out with the commit, to whoever is listening. *)
Commit(x) == /\ w[x].at = "numbered"
             /\ w' = [w EXCEPT ![x].at = "done"] /\ committed' = committed \cup {w[x].n}
             /\ signal' = (signal \/ (link /\ listening))
             /\ UNCHANGED <<next, link, drops, reader, after, seen, snap, listening>>

Drop == /\ link /\ drops < MaxDrops /\ link' = FALSE /\ drops' = drops + 1
        /\ UNCHANGED <<next, w, committed, reader, after, seen, snap, listening, signal>>
(* On reconnecting, everyone is woken in case they missed something. *)
Reconnect == /\ ~link /\ link' = TRUE /\ signal' = (signal \/ listening)
             /\ UNCHANGED <<next, w, committed, drops, reader, after, seen, snap, listening>>

Subscribe(from, to) == /\ reader = from /\ reader' = to /\ listening' = TRUE /\ signal' = FALSE
                       /\ UNCHANGED <<next, w, committed, link, drops, after, seen, snap>>
Look(from, to) == /\ reader = from /\ reader' = to /\ snap' = {n \in committed : n > after}
                  /\ UNCHANGED <<next, w, committed, link, drops, after, seen, listening, signal>>
Begin == IF SubscribeFirst THEN Subscribe("begin", "look") \/ Look("look", "decide")
                           ELSE Look("begin", "subscribe") \/ Subscribe("subscribe", "decide") \/ Look("look", "decide")
(* Some of what it found, oldest first, or else it waits. *)
Decide == /\ reader = "decide"
          /\ IF snap = {} THEN reader' = "wait" /\ UNCHANGED <<after, seen, listening>>
             ELSE \E upto \in snap : /\ seen' = seen \cup {n \in snap : n <= upto}
                                     /\ after' = upto /\ reader' = "begin" /\ listening' = FALSE
          /\ UNCHANGED <<next, w, committed, link, drops, snap, signal>>
Wake == /\ reader = "wait" /\ signal /\ signal' = FALSE /\ reader' = "look"
        /\ UNCHANGED <<next, w, committed, link, drops, after, seen, snap, listening>>

Next == Drop \/ Reconnect \/ Begin \/ Decide \/ Wake \/ \E x \in Writers : Number(x) \/ Commit(x)
Spec == Init /\ [][Next]_vars /\ WF_vars(Reconnect) /\ WF_vars(Begin) /\ WF_vars(Decide) /\ WF_vars(Wake)
             /\ \A x \in Writers : WF_vars(Number(x)) /\ WF_vars(Commit(x))

-----------------------------------------------------------------------------
(* Nothing it has read past was missed. *)
NothingSkipped == \A n \in committed : n <= after => n \in seen
(* It's never left waiting with mail it could have had. *)
NoLostWakeup == reader = "wait" /\ link /\ ~signal => \A n \in committed : n <= after
AllArrives == <>(\A x \in Writers : w[x].at = "done" /\ w[x].n \in seen)
=============================================================================
