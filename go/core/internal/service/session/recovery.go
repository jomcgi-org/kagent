package session

import (
	"context"
	"errors"
	"fmt"

	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"github.com/kagent-dev/kagent/go/core/internal/database"
	"github.com/kagent-dev/kagent/go/core/internal/substrate"
)

// errRuntimeUnrecoverable tells the client to delete the Session. Transient
// Substrate and database failures must not wrap it, so they stay retryable.
var errRuntimeUnrecoverable = fmt.Errorf("runtime cannot be recovered: %w", database.ErrFailedPrecondition)

func lifecycleIdle(session *apiv1.Session) bool {
	return session.State == apiv1.RuntimeState_RUNTIME_STATE_READY && session.Operation == apiv1.RuntimeOperation_RUNTIME_OPERATION_NONE
}

type crashObservation struct {
	generation *database.SessionGeneration
	actor      *ateapipb.Actor
}

func (o crashObservation) crashed() bool {
	return o.actor.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_CRASHED
}

func (o crashObservation) suspended() bool {
	status := o.actor.GetStatus()
	return status.GetState() == ateapipb.ActorState_ACTOR_STATE_SUSPENDED && status.GetWorkerAssignment() == nil
}

// observeCrash treats a missing, replaced, or retemplated Actor as unrecoverable,
// never as a crash: reverting it would restore the wrong runtime.
//
// The generation is read before the Actor. A concurrent revert keeps the Actor UID
// and returns to READY, so only the generation shows that an observation predates
// it. The UID changes only through a lifecycle operation, so admission's locked
// generation check also rejects a stale UID.
func (w *ActorWorkflow) observeCrash(ctx context.Context, session *apiv1.Session) (crashObservation, error) {
	generation, err := w.store.GetSessionGeneration(ctx, session.Id)
	if errors.Is(err, database.ErrNotFound) {
		return crashObservation{}, fmt.Errorf("runtime Session was deleted: %w", errRuntimeUnrecoverable)
	}
	if err != nil {
		return crashObservation{}, err
	}
	binding := substrate.ActorBinding{Atespace: generation.TemplateAtespace, Name: substrate.ActorName(session.Id),
		TemplateAtespace: generation.TemplateAtespace, TemplateName: generation.TemplateName}
	actor, err := w.actors.GetActor(ctx, binding.Atespace, binding.Name)
	if status.Code(err) == codes.NotFound {
		return crashObservation{}, fmt.Errorf("runtime Actor is missing: %w", errRuntimeUnrecoverable)
	}
	if err != nil {
		return crashObservation{}, err
	}
	if !binding.Matches(actor) {
		return crashObservation{}, fmt.Errorf("runtime Actor identity or template changed: %w", errRuntimeUnrecoverable)
	}
	if actor.GetMetadata().GetUid() != generation.ActorUID {
		return crashObservation{}, fmt.Errorf("runtime Actor was replaced: %w", errRuntimeUnrecoverable)
	}
	return crashObservation{generation: generation, actor: actor}, nil
}

// Revert restores a confirmed crashed runtime without replaying its interrupted turn.
// Nothing retries an admitted recovery in the background; the caller retries until
// it succeeds. A suspended runtime gets its held idle suspension claims finished
// (finishSuspendedQuiescence). Any other runtime that is not crashed, including
// after a revert whose response was lost, is returned unchanged.
func (w *ActorWorkflow) Revert(ctx context.Context, session *apiv1.Session) (*apiv1.Session, error) {
	if database.CrashRecoveryAdmitted(session) {
		return w.run(ctx, session.Id, apiv1.RuntimeOperation_RUNTIME_OPERATION_REVERT, false)
	}
	// Another lifecycle operation owns the Actor; a retry converges once it finishes.
	if session.Operation != apiv1.RuntimeOperation_RUNTIME_OPERATION_NONE {
		return nil, database.ErrConflict
	}
	if !lifecycleIdle(session) {
		return session, nil
	}
	// run bounds a joined attempt. Admission bounds its own reads and execution.
	ctx, cancel := context.WithTimeout(ctx, database.RuntimeOperationTimeout)
	defer cancel()
	observed, err := w.observeCrash(ctx, session)
	if err != nil {
		return nil, err
	}
	if observed.suspended() {
		return w.finishSuspendedQuiescence(ctx, session, observed.actor)
	}
	if !observed.crashed() {
		return session, nil
	}
	actor := observed.actor
	snapshot := substrate.LatestDurableActorSnapshot(actor)
	operation, err := w.store.BeginCrashedSessionRecovery(ctx, observed.generation, database.SessionTaskSnapshot{
		Atespace: actor.GetMetadata().GetAtespace(), URI: substrate.SnapshotURI(snapshot),
		Fidelity: snapshot.GetFidelity().String(),
	})
	if err != nil {
		return nil, err
	}
	return w.execute(ctx, operation)
}

// finishSuspendedQuiescence ends idle suspension claims that a suspended Actor
// has already satisfied. A worker keeps its claim when it cannot tell whether
// SuspendActor took effect (for example, the call timed out after Substrate
// suspended the Actor), and nothing retries it. The claim then refuses every
// turn, and crash recovery does not apply because the Actor is not CRASHED.
// Substrate now reports the Actor SUSPENDED with no worker, so this records the
// Actor's latest snapshot for each claim, as the worker would have. Each finish
// runs under the Session lock and is bound to the claim's executor ID, so a
// late finish by the worker changes nothing.
func (w *ActorWorkflow) finishSuspendedQuiescence(ctx context.Context, session *apiv1.Session, actor *ateapipb.Actor) (*apiv1.Session, error) {
	claims, err := w.store.ListHeldSessionQuiescence(ctx, session.Id)
	if errors.Is(err, database.ErrNotFound) {
		return nil, fmt.Errorf("runtime Session was deleted: %w", errRuntimeUnrecoverable)
	}
	if err != nil {
		return nil, err
	}
	if len(claims) == 0 {
		return session, nil
	}
	// The same rule as Quiesce: only a durable VOLUMES copy of the newest
	// generation covers the claimed boundary. A copy still uploading converges
	// on a retry.
	snapshot := substrate.LatestActorSnapshot(actor)
	uri := substrate.SnapshotURI(snapshot)
	if uri == "" || snapshot.GetFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES {
		return nil, fmt.Errorf("suspended Actor has no durable volumes snapshot yet: %w", database.ErrConflict)
	}
	boundary := &database.SessionTaskSnapshot{
		Atespace: actor.GetMetadata().GetAtespace(), URI: uri, Fidelity: snapshot.GetFidelity().String(),
	}
	for _, claim := range claims {
		if err := w.store.FinishSessionQuiescence(ctx, claim, boundary); err != nil {
			return nil, fmt.Errorf("finish held idle suspension of Session %s: %w", session.Id, err)
		}
	}
	return session, nil
}
