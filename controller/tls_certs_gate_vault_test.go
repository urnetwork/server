// The certs routes' own gate, built from vault's file as api builds it, over a store that answers S3.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

const tlsCertsGateTestBucket = "meta-bucket"

type tlsCertsGateTestObject struct {
	Key          string
	Size         int64
	ETag         string
	LastModified string
}

type tlsCertsGateTestList struct {
	XMLName     xml.Name `xml:"ListBucketResult"`
	IsTruncated bool
	Contents    []tlsCertsGateTestObject
}

// The reads of S3 a gate cache makes, GET and LIST, answered from a fixture's cluster.
func tlsCertsGateTestStore(cluster sidecar.BlobCluster) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, ok := strings.CutPrefix(r.URL.Path, "/"+tlsCertsGateTestBucket+"/"); ok && key != "" && r.Method == http.MethodGet {
			object, err := cluster.Get(r.Context(), key)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				return
			}
			defer object.Body.Close()
			w.Header().Set("ETag", strconv.Quote(object.Etag))
			w.Header().Set("Last-Modified", object.LastModified.UTC().Format(http.TimeFormat))
			w.Header().Set("Content-Length", strconv.FormatInt(object.ByteCount, 10))
			io.Copy(w, object.Body)
			return
		}
		query := r.URL.Query()
		if r.Method != http.MethodGet || query.Get("list-type") != "2" {
			// the clusters' own checks, which nothing here waits for
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		limit, err := strconv.Atoi(query.Get("max-keys"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		objects, more, err := cluster.List(r.Context(), query.Get("prefix"), query.Get("start-after"), limit)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		list := &tlsCertsGateTestList{IsTruncated: more}
		for _, object := range objects {
			list.Contents = append(list.Contents, tlsCertsGateTestObject{
				Key: object.Key, Size: object.ByteCount, ETag: strconv.Quote(object.Etag), LastModified: object.LastModified.UTC().Format(time.RFC3339),
			})
		}
		w.Header().Set("Content-Type", "application/xml")
		xml.NewEncoder(w).Encode(list)
	})
}

// A publish a person said yes to is in force at certs: its gate cache runs §16.6's spend check on the GrantActivate that
// spends the yes. A cache without it reads the grant as void, and the device's order for the name is refused.
func TestTlsCertsGateFromVaultHoldsAnApprovedPublish(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		net := sidecartest.NewNet(t.Context(), nil)
		defer net.Close()
		tier, err := net.AdmissionTier()
		if err != nil {
			tb.Fatal(err)
		}
		tier.AclCompile = sidecartest.AclAdmissionCompile
		tier.AclSpendCheck = sidecar.NewSpendCheck(nil)
		admission := sidecartest.NewAdmissionNet(t, tier)
		defer admission.Close()

		// the owner's laptop asks and spends, and the owner's phone says yes
		laptop := admission.Owner()
		phone := admission.Device("the owner's phone", laptop.MemberId)
		admission.AdmitDevice(laptop, phone, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED))
		now := net.Host().ClockOrReal().Now()
		// the implicit document's first requests rule (§8.5), after its four grants
		ruleSha256 := sha256.Sum256([]byte("urnetwork-sidecar-v1/acl-implicit-rule\x00\x00\x00\x00\x04"))
		action, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
			Kind: uint32(sidecar.SidecarActionPublish), Host: "blog", Port: 443,
			Audience: uint32(protocol.AclAudience_ACL_AUDIENCE_MEMBERS), AppMode: uint32(protocol.AclAppMode_ACL_APP_MODE_HTTP),
			ExpiresMillis: now.Add(2 * time.Hour).UnixMilli(), RuleId: ruleSha256[:16], Subject: laptop.SidecarId.Bytes(),
			GrantDst: []string{"dns:blog", "sock:tls/443/blog"}, GrantAllow: []string{"publish", "listen"},
		})
		if err != nil {
			tb.Fatal(err)
		}
		approvalId := sidecar.NewId()
		payloadSha256 := action.PayloadSha256()
		requestSha256 := sha256.Sum256([]byte("the laptop's request"))
		decisionBody, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ApprovalDecision{
			ApprovalId:         approvalId.Bytes(),
			RequestSha256:      requestSha256[:],
			PayloadSha256:      payloadSha256[:],
			Decision:           uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE),
			Uses:               1,
			NotAfterMillis:     now.Add(time.Hour).UnixMilli(),
			ApproverMemberId:   phone.MemberId.Bytes(),
			Channel:            uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE),
			RequesterSidecarId: laptop.SidecarId.Bytes(),
			AuthPin:            admission.Tip(),
			Version:            1,
		})
		if err != nil {
			tb.Fatal(err)
		}
		grantId := sidecar.AclGrantId(approvalId, payloadSha256)
		admission.MustLand(admission.Sign(laptop, bridge.SignedType_SIGNED_GRANT_ACTIVATE, &protocol.GrantActivate{
			Header: admission.Header(), GrantId: grantId[:], CanonicalAction: action.Bytes, Decisions: []*bridge.Signed{{
				Body:      decisionBody,
				SignerId:  phone.SidecarId.Bytes(),
				Signature: sidecartest.SigningKeyOf(phone.Key).Sign(sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION, decisionBody),
				Type:      uint32(bridge.SignedType_SIGNED_APPROVAL_DECISION),
			}},
		}))

		store := httptest.NewServer(tlsCertsGateTestStore(tier.Cluster))
		defer store.Close()
		defer server.Vault.PushSimpleResource("file-clusters-"+tlsCertsFileClustersService+".yml", fmt.Appendf(nil, `clusters:
  %s:
    kind: metadata
    first: true
    endpoints: [%s]
    access_key: synthetic-access
    secret_key: synthetic-secret
    bucket: %s
    region: us-east-1
`, tier.Cluster.ClusterId(), strings.TrimPrefix(store.URL, "http://"), tlsCertsGateTestBucket))()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate, err := tlsCertsGateFromVault(ctx)
		if err != nil {
			tb.Fatal(err)
		}
		defer gate.Close()
		// only a failure's bound
		waitCtx, waitCancel := context.WithTimeout(ctx, time.Minute)
		defer waitCancel()
		networkId := admission.NetworkId()
		if err := gate.States.(*sidecar.AclGateCache).AwaitVersion(waitCtx, networkId, admission.Tip().GetVersion()); err != nil {
			tb.Fatal(err)
		}
		snapshot, status := gate.States.State(networkId)
		if status != sidecar.AclGateLoaded {
			tb.Fatalf("the network's state is %d", status)
		}
		if names := snapshot.Acl.PublishedNames(now); len(names) != 1 || names[0].Host != "blog" || names[0].Port != 443 {
			tb.Fatalf("the approved publish is not in force: %d names", len(names))
		}
	})
}
