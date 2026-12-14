// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/ethereum/go-ethereum/common"
)

type protectionNoticeKind uint8

const (
	protectionRootStop protectionNoticeKind = iota
	protectionBacklog
	protectionClockDiscovery
	protectionBoundaryDiscovery
	protectionStopWinner
	protectionEqualResultRivalJoin
	protectionFailedRoot
	protectionCommitmentLoss
	protectionDifferentStopStage
	protectionLostEpochStage
	protectionSettlementWait
	protectionDifferentStopAccept
	protectionForeclosureWait
	protectionBondBlocked
	protectionEpochAdmission
	protectionVerificationRefresh
	protectionApplicationLinks
	protectionRootJoinCheck
	protectionLateRootJoin
	protectionBacklogInfo
)

type protectionNoticeKey struct {
	root       common.Address
	kind       protectionNoticeKind
	commitment common.Hash
}

type protectionNoticeIdentity struct {
	cause                         string
	epoch, close                  uint64
	available, closed, lastChance bool
	backlogWarning                sealWarning
}

type protectionNotice struct {
	identity protectionNoticeIdentity
	warnedAt time.Time
}

// protectionNoticeDue admits and records a notice that protectionNoticeDueAfter
// admits for publicationWarningInterval.
func (s *Service) protectionNoticeDue(appID int64, key protectionNoticeKey, identity protectionNoticeIdentity) bool {
	if !s.protectionNoticeDueAfter(appID, key, identity, publicationWarningInterval) {
		return false
	}
	s.recordProtectionNotice(appID, key, identity)
	return true
}

// protectionNoticeDueAfter admits a new identity at once and the same identity
// again after interval. It does not record the notice.
func (s *Service) protectionNoticeDueAfter(
	appID int64, key protectionNoticeKey, identity protectionNoticeIdentity, interval time.Duration,
) bool {
	previous := s.protectionNotices[appID][key]
	return previous.identity != identity || time.Since(previous.warnedAt) >= interval
}

func (s *Service) recordProtectionNotice(appID int64, key protectionNoticeKey, identity protectionNoticeIdentity) {
	if s.protectionNotices == nil {
		s.protectionNotices = make(map[int64]map[protectionNoticeKey]protectionNotice)
	}
	if s.protectionNotices[appID] == nil {
		s.protectionNotices[appID] = make(map[protectionNoticeKey]protectionNotice)
	}
	s.protectionNotices[appID][key] = protectionNotice{identity: identity, warnedAt: time.Now()}
}

// Each discovery site owns its incident. Success at another site cannot clear it.
func (s *Service) reportProtectionDiscovery(app *model.Application, kind protectionNoticeKind, cause error) {
	key := protectionNoticeKey{kind: kind}
	if cause == nil {
		delete(s.protectionNotices[app.ID], key)
		return
	}
	// Moving heads and provider wrapper text do not identify a new incident.
	if s.protectionNoticeDue(app.ID, key, protectionNoticeIdentity{}) {
		prtprotection.ReportUnavailable(s.Logger, app, cause)
	}
}
