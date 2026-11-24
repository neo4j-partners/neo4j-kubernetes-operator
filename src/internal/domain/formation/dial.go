package formation

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	neo4jv1 "github.com/neo4j/neo4j-kubernetes-operator/src/api/v1"
	intneo4j "github.com/neo4j/neo4j-kubernetes-operator/src/internal/neo4j"
	"github.com/neo4j/neo4j-kubernetes-operator/src/internal/oracle"
	"github.com/neo4j/neo4j-kubernetes-operator/src/internal/render"
	rendersecrets "github.com/neo4j/neo4j-kubernetes-operator/src/internal/render/secrets"
)

// Dial opens an admin Bolt session to the target's system-database leader, reusing the same
// NEO-004 TLS policy and delegated-auth-secret checks as the formation Reconciler. Satellite
// controllers (e.g. Neo4jRestore) that need admin Bolt but do not own the formation loop call
// this instead of duplicating the dial. Unlike the Reconciler's own path it emits any TLS
// warning directly on recorder (no advisory memo) — a restore is one-shot, not a hot loop.
func Dial(ctx context.Context, c client.Client, recorder record.EventRecorder, neo4j *neo4jv1.Neo4j) (intneo4j.Admin, error) {
	return dialAt(ctx, c, recorder, neo4j, AdminBoltURI(neo4j))
}

// dialAt is Dial against an explicit Bolt URI. The system-DB admin path uses AdminBoltURI (neo4j://
// routing to the leader); the TLS-reload path dials each member's own bolt:// directly, because
// dbms.security.reloadTLS() is node-local and routing would reload an arbitrary member.
func dialAt(ctx context.Context, c client.Client, recorder record.EventRecorder, neo4j *neo4jv1.Neo4j, uri string) (intneo4j.Admin, error) {
	ctxRender := render.ClientServiceContext(neo4j)
	var secret corev1.Secret
	key := types.NamespacedName{Name: ctxRender.AuthSecretName(), Namespace: ctxRender.Namespace()}
	if err := c.Get(ctx, key, &secret); err != nil {
		return nil, fmt.Errorf("auth secret: %w", err)
	}
	if err := rendersecrets.RequireAuthSecretDelegated(&secret, neo4j); err != nil {
		return nil, err
	}
	user, pass, err := intneo4j.ParseAuthSecret(string(secret.Data["NEO4J_AUTH"]))
	if err != nil {
		return nil, err
	}
	return dialWithAt(ctx, c, recorder, neo4j, uri, user, pass)
}

// DialWith opens an admin Bolt session with explicit credentials, reusing the same NEO-004 TLS
// policy as Dial. Callers that already hold a validated credential — notably password rotation,
// which must try the old password read from the live auth Secret and the new one staged in a
// separate Secret (ADR-019) — use this instead of Dial, which always reads the instance's live
// auth Secret. The caller is responsible for the delegation check on whichever Secret the
// credential came from.
func DialWith(ctx context.Context, c client.Client, recorder record.EventRecorder, neo4j *neo4jv1.Neo4j, user, pass string) (intneo4j.Admin, error) {
	return dialWithAt(ctx, c, recorder, neo4j, AdminBoltURI(neo4j), user, pass)
}

// dialWithAt opens an admin Bolt session with an explicit Bolt URI and explicit credentials — the
// common core of dialAt (derives creds, threads a per-member/routed URI) and DialWith (explicit
// creds, routed leader URI).
func dialWithAt(ctx context.Context, c client.Client, recorder record.EventRecorder, neo4j *neo4jv1.Neo4j, uri, user, pass string) (intneo4j.Admin, error) {
	opts, err := dialOpts(ctx, c, recorder, neo4j)
	if err != nil {
		return nil, err
	}
	return intneo4j.Connect(ctx, uri, user, pass, opts)
}

// dialOpts builds NEO-004 connect options without the Reconciler's advisory memo. It reuses
// loadBoltRootCAs (verified TLS) and the same insecure/refuse fallbacks.
func dialOpts(ctx context.Context, c client.Client, recorder record.EventRecorder, neo4j *neo4jv1.Neo4j) (intneo4j.ConnectOpts, error) {
	if BoltTLSEnabled(neo4j) {
		pool, err := loadBoltRootCAs(ctx, c, neo4j)
		if err != nil {
			return intneo4j.ConnectOpts{}, err
		}
		return intneo4j.ConnectOpts{RootCAs: pool}, nil
	}
	if neo4j.Spec.Trust != nil && neo4j.Spec.Trust.InsecureAdminConnection {
		if recorder != nil {
			recorder.Event(neo4j, corev1.EventTypeWarning, oracle.ReasonInsecureAdminConnection.String(),
				"operator admin Bolt is unencrypted (trust.insecureAdminConnection=true); prefer trust.certificates.bolt")
		}
		return intneo4j.ConnectOpts{AllowPlaintext: true}, nil
	}
	msg := "admin Bolt requires trust.certificates.bolt (verified TLS) or trust.insecureAdminConnection=true (NEO-004)"
	if recorder != nil {
		recorder.Event(neo4j, corev1.EventTypeWarning, oracle.ReasonAdminBoltTLSRequired.String(), msg)
	}
	return intneo4j.ConnectOpts{}, fmt.Errorf("%s", msg)
}
