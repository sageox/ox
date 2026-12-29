package main

import (
	"github.com/sageox/ox/internal/api"
	"github.com/sageox/ox/internal/lfs"
)

// sessionUploadEffects is the narrow orchestration boundary between durable
// local session state and the fallible external effects used to publish it.
// Filesystem preparation and metadata writes deliberately remain real: tests
// exercise the same cache/ledger artifacts production writes while replacing
// only network and git effects that cannot be made deterministic in-process.
//
// Keep this value explicit (rather than a package global) so parallel tests do
// not race by swapping process-wide hooks.
type sessionUploadEffects struct {
	uploadLFS         func(projectRoot, sessionDir string) (map[string]lfs.FileRef, error)
	uploadTraces      func(projectRoot, cacheDir, sessionDir string) (map[string]lfs.FileRef, error)
	commitInitial     func(ledgerPath, sessionName string) error
	commitInitialMeta func(ledgerPath, sessionName string, meta *lfs.SessionMeta) error
	commitRetry       func(ledgerPath, sessionName string, includeSummary bool) error
	commitRetryMeta   func(ledgerPath, sessionName string, includeSummary bool, meta *lfs.SessionMeta) error
	reconcilePlans    func(projectRoot string, slugs []string, sessionID string)
	finalizeLinkage   func(projectRoot, sessionDir string, meta *lfs.SessionMeta, sessionName string) []api.PRLinkMiss
	notifyUploaded    func(projectRoot string, meta *lfs.SessionMeta, sessionName string) ([]api.PRLinkMiss, bool)
}

func (e sessionUploadEffects) runCommitInitial(ledgerPath, sessionName string, meta *lfs.SessionMeta) error {
	if e.commitInitialMeta != nil {
		return e.commitInitialMeta(ledgerPath, sessionName, meta)
	}
	return e.commitInitial(ledgerPath, sessionName)
}

func (e sessionUploadEffects) runCommitRetry(ledgerPath, sessionName string, includeSummary bool, meta *lfs.SessionMeta) error {
	if e.commitRetryMeta != nil {
		return e.commitRetryMeta(ledgerPath, sessionName, includeSummary, meta)
	}
	return e.commitRetry(ledgerPath, sessionName, includeSummary)
}

func productionSessionUploadEffects() sessionUploadEffects {
	return sessionUploadEffects{
		uploadLFS:         uploadSessionLFS,
		uploadTraces:      uploadSessionTraces,
		commitInitial:     commitAndPushLedger,
		commitInitialMeta: commitAndPushLedgerWithMeta,
		commitRetry:       commitAndPushLedgerWithExtras,
		commitRetryMeta:   commitAndPushLedgerWithExtrasAndMeta,
		reconcilePlans:    reconcileProducedPlansAtStop,
		finalizeLinkage:   finalizeLinkageAfterPush,
		notifyUploaded:    notifySessionUploaded,
	}
}
