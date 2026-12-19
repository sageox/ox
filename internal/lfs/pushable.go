package lfs

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/sageox/ox/internal/gitutil"
	"github.com/sageox/ox/internal/lfs/pointer"
)

// NewPushableVerifier returns the gitutil.PointerVerifier the automatic Ledger
// commit uses to keep ox from committing a pointer whose object the server does
// not hold: such a commit is rejected with "LFS objects are missing" and wedges
// every later push from the machine.
//
// A pointer is vouched for when either
//
//  1. the Ledger's upstream branch already carries the same pointer at the same
//     path (the server accepted it when it was pushed), or
//  2. the LFS store reports the object present (the same Batch API probe that
//     upload verification uses).
//
// Anything else is unproven. A probe that cannot reach a verdict (no
// credentials, network or 5xx errors) returns an error, never "present": the
// caller then holds the unit, because holding is recoverable and a wedged push
// is not.
func NewPushableVerifier(endpointURL string) gitutil.PointerVerifier {
	return pushableVerifier(func(ctx context.Context, ledgerPath string) (*Client, error) {
		return NewClientFromLedgerContext(ctx, ledgerPath, endpointURL)
	})
}

func pushableVerifier(newClient func(ctx context.Context, ledgerPath string) (*Client, error)) gitutil.PointerVerifier {
	return func(ctx context.Context, ledgerPath string, pointers []gitutil.LedgerPointer) (map[string]string, error) {
		unproven := map[string]string{}
		var probe []gitutil.LedgerPointer
		for _, ptr := range pointers {
			if upstreamHoldsPointer(ctx, ledgerPath, ptr) {
				continue
			}
			probe = append(probe, ptr)
		}
		if len(probe) == 0 {
			return unproven, nil
		}
		client, err := newClient(ctx, ledgerPath)
		if err != nil {
			return nil, fmt.Errorf("open LFS client: %w", err)
		}
		const chunk = 50 // keeps the batch body under WAF limits, as reconcile does
		for start := 0; start < len(probe); start += chunk {
			part := probe[start:min(start+chunk, len(probe))]
			objects := make([]BatchObject, len(part))
			for i, ptr := range part {
				objects[i] = BatchObject{OID: FileRef{OID: ptr.OID}.BareOID(), Size: ptr.Size}
			}
			resp, err := client.BatchDownloadContext(ctx, objects)
			if err != nil {
				return nil, fmt.Errorf("LFS presence probe: %w", err)
			}
			status := map[string]*ObjectError{}
			seen := map[string]bool{}
			for _, obj := range resp.Objects {
				seen[obj.OID] = true
				status[obj.OID] = obj.Error
			}
			for i, ptr := range part {
				oid := objects[i].OID
				switch objErr := status[oid]; {
				case !seen[oid]:
					unproven[ptr.Path] = "store did not report " + oid
				case objErr == nil:
				case objErr.Code == http.StatusNotFound:
					unproven[ptr.Path] = "not on the LFS store (" + oid + ")"
				default:
					return nil, fmt.Errorf("LFS presence probe inconclusive for %s: HTTP %d", oid, objErr.Code)
				}
			}
		}
		return unproven, nil
	}
}

// upstreamHoldsPointer reports whether the Ledger's upstream branch already has
// exactly this pointer at ptr.Path. Any failure answers false, which sends the
// pointer to the store probe.
func upstreamHoldsPointer(ctx context.Context, ledgerPath string, ptr gitutil.LedgerPointer) bool {
	blob, err := gitutil.ReadBlob(ctx, ledgerPath, "@{upstream}", ptr.Path)
	if err != nil {
		return false
	}
	oid, size, err := pointer.Parse(string(blob))
	if err != nil {
		return false
	}
	return strings.TrimPrefix(oid, "sha256:") == strings.TrimPrefix(ptr.OID, "sha256:") && size == ptr.Size
}
