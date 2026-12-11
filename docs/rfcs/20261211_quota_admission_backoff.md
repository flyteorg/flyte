# [RFC] Per-namespace backoff for ResourceQuota admission

**Authors:**

- @popojk

## Goal

Cut the number of pod `Create` calls the executor sends while tasks wait for ResourceQuota admission, without leaving freed quota idle.

## Background

- With #8209, a pod rejected by ResourceQuota waits in `WAITING_FOR_RESOURCES` and the executor re-sends `Create` on every reconcile (10s).
- Each waiting action does this on its own, so 500 actions in a full namespace send about 50 rejected POSTs per second.
- These calls go through the full admission chain and share the executor's client rate limiter, which slows creates, updates and deletes for every other project.
- Flyte 1 (propeller) already solved this with a per-namespace backoff; Flyte 2 has no equivalent.

## Proposal

Port the Flyte 1 design into the executor's k8s plugin manager (`executor/pkg/plugin/k8s`).

- **State per namespace.** The executor keeps, in memory, one entry per namespace: the time `Create` may be tried again, a backoff exponent, and the smallest rejected request per resource.
- **On quota rejection.** If no backoff is active, start one of `baseDelay × 2^n` (capped at `maxDelay`). For each exceeded resource, record the smallest request rejected so far: any later request at or above it would also be rejected. Exceeded resources are read from the error's `requested:` field, which lists only those.
- **Before `Create`.** While the backoff is active, a task that requests at least the recorded amount of any resource returns `WAITING_FOR_RESOURCES` without calling the API server.
- **Smaller tasks still try.** The backoff only holds back tasks at or above a recorded amount; a task below every recorded amount sends `Create` even during the backoff, so freed quota can still be used.
- **On success.** Any successful `Create` in the namespace clears its entry.
- **Unchanged.** The hard-limit fast fail from #8209 and the queued timeout from #8114 work as before.

### Example

The quota is 10Gi of memory and 9Gi is used. Tasks A (4Gi), B (6Gi) and C (512Mi) are waiting.

1. A is rejected: the namespace backs off for 2s and records "memory ≥ 4Gi does not fit".
2. B (6Gi) reconciles within those 2s: it is held back without an API call.
3. C (512Mi) is below the recorded 4Gi: it sends `Create`, succeeds, and the namespace entry is cleared.

### Configuration

| Key | Default | Meaning |
|---|---|---|
| `plugins.k8s.quotaBackoff.baseDelay` | `2s` | First backoff; `0` disables the feature. |
| `plugins.k8s.quotaBackoff.maxDelay` | `20s` | Longest single backoff. |
