------------------------------ MODULE Webhook ------------------------------
(* One event for one webhook (store.ClaimWebhook, webhook.deliver,          *)
(* store.RecordDelivery). As in Outbox, a worker may stop or be very slow.  *)
(* An agent can also ask for the event to be sent again at any time.        *)
EXTENDS Naturals
CONSTANTS Workers, MaxAttempts, MaxCrashes, MaxSlow, MaxRetries,
          SuccessWins   \* FALSE is how it was first written, which the checker found wrong

VARIABLES status, attempts, due, job, acked, ackedSince, crashes, slow, retries
vars == <<status, attempts, due, job, acked, ackedSince, crashes, slow, retries>>
Idle == [at |-> "idle"]

Init == /\ status = "pending" /\ attempts = 0 /\ due = TRUE /\ job = [w \in Workers |-> Idle]
        /\ acked = FALSE /\ ackedSince = FALSE /\ crashes = 0 /\ slow = 0 /\ retries = 0

Claim(w) == /\ job[w].at = "idle" /\ status = "pending" /\ due
            /\ attempts' = attempts + 1 /\ due' = FALSE
            /\ job' = [job EXCEPT ![w] = [at |-> "claimed", attempt |-> attempts + 1]]
            /\ UNCHANGED <<status, acked, ackedSince, crashes, slow, retries>>
Post(w) == /\ job[w].at = "claimed"
           /\ \E ok \in BOOLEAN : /\ job' = [job EXCEPT ![w] = [at |-> "answered", attempt |-> @.attempt, ok |-> ok]]
                                  /\ acked' = (acked \/ ok) /\ ackedSince' = (ackedSince \/ ok)
           /\ UNCHANGED <<status, attempts, due, crashes, slow, retries>>
Record(w) == LET j == job[w]
                 now == IF j.ok THEN "delivered" ELSE IF j.attempt >= MaxAttempts THEN "failed" ELSE "pending" IN
  /\ j.at = "answered" /\ job' = [job EXCEPT ![w] = Idle]
  /\ IF SuccessWins
     THEN (* A success always counts. A failure counts only from the latest attempt. *)
          IF status # "delivered" /\ (j.ok \/ (status = "pending" /\ j.attempt = attempts))
          THEN status' = now /\ due' = FALSE ELSE UNCHANGED <<status, due>>
     ELSE IF status = "pending" THEN status' = now /\ due' = FALSE ELSE UNCHANGED <<status, due>>
  /\ UNCHANGED <<attempts, acked, ackedSince, crashes, slow, retries>>
Crash(w) == /\ job[w].at # "idle" /\ crashes < MaxCrashes /\ crashes' = crashes + 1
            /\ job' = [job EXCEPT ![w] = Idle] /\ UNCHANGED <<status, attempts, due, acked, ackedSince, slow, retries>>
Working == \E w \in Workers : job[w].at # "idle" /\ job[w].attempt = attempts
Due == /\ status = "pending" /\ ~due /\ ~Working /\ due' = TRUE
       /\ UNCHANGED <<status, attempts, job, acked, ackedSince, crashes, slow, retries>>
Slow == /\ status = "pending" /\ ~due /\ Working /\ slow < MaxSlow /\ due' = TRUE /\ slow' = slow + 1
        /\ UNCHANGED <<status, attempts, job, acked, ackedSince, crashes, retries>>
Retry == /\ retries < MaxRetries /\ retries' = retries + 1
         /\ status' = "pending" /\ attempts' = 0 /\ due' = TRUE /\ ackedSince' = FALSE
         /\ UNCHANGED <<job, acked, crashes, slow>>

Next == Due \/ Slow \/ Retry \/ \E w \in Workers : Claim(w) \/ Post(w) \/ Record(w) \/ Crash(w)
Spec == Init /\ [][Next]_vars /\ WF_vars(Due) /\ \A w \in Workers : WF_vars(Claim(w)) /\ WF_vars(Post(w)) /\ WF_vars(Record(w))

-----------------------------------------------------------------------------
Quiet == \A w \in Workers : job[w].at = "idle"
DeliveredIsTrue == status = "delivered" => acked
(* "failed" means the app never took it, since it was last asked for. *)
FailedIsTrue == status = "failed" /\ Quiet /\ crashes = 0 => ~ackedSince
(* Every event ends one way or the other. *)
Ends == <>[](status # "pending")
=============================================================================
