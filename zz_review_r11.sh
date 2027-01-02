#!/usr/bin/env bash
# Review runs, round 11 (scratch branch only; not for merge). One shard per
# HEAVY_SHARD. Each run prints RESULT <label> want=<0|red> exit=<code>; the
# script exits 1 if a base run fails or a mutant run passes.
set -u
export GHOST_WISPR_TEST_TMP_ON_DISK=1
root=$(pwd)
bin=$(mktemp -d)
fail=0
CMD_NEW='^(TestADeletionsSummaryIsMadeAfterARestartOnAUnitThatRefinesNothing|TestAPassReadsTheStartsOwnersNotARowARetryChanged|TestARefusedFailureWriteLeavesTheOwedSummaryToTheNextStartsRetry|TestARetryALiveCutRefusesLeavesNothingHeld|TestRTFailedAutomaticRetryWarnsOfNothing|TestRTFailedRetryClearsTheFailureWarning|TestRTFailedRetryClearsTheStartsWarning|TestRTMergedAwaySessionKeepsItsRetryWarning|TestRTNewerClaimFailsAndTheOlderTranscriptIsDropped|TestRTNewerMarkFailsAndTheOlderSummaryIsDropped|TestRTOlderSummaryLandsThenARealStop|TestRTPressDuringTheAutomaticRetrysSealWaitIsLost|TestRTPressDuringTheAutomaticRetrysTranscription|TestRTRegenerateFailureAfterACompletedRetry|TestRTRetryCutOffInItsRestore|TestRTRetryDuringAnOlderAttemptsSummaryIsDropped|TestRTRetrySummaryReplacesALaterRequestedOne|TestRTStartBackfillFailureAfterTheAutomaticRetry|TestRTStartWarnsToPressARefusedRetry|TestSol2ExhaustedWarningCannotLandAfterSuccessfulRetry|TestSol2MergedSummaryReleaseAfterNewerAttempt|TestSol2RestoreFailureRetryWarningSurvivesRestart|TestTheDeletionRecoveryLeavesASessionTheStartsRetryOwnsToIt|TestTheDeletionRecoveryLeavesASummaryTheStartsBackfillRuns|TestTheDeletionRecoveryLeavesTheSummaryOfACutItDoesNotOwnToTheBackfill|TestTheDeletionRecoveryMakesAnOwedEmptySummaryWhenItsRestoreFails|TestTheDeletionRecoveryReadsWhetherTheStartRanTheBackfillNotTheSettingNow|TestTheStartsBackfillAndTheDeletionRecoveryAgreeOnTheirSessions|TestTheStartsDeletionRecoveryAloneMakesADeletionsOwedSummary|TestTheStartsDeletionRecoveryMakesEverySummaryTheBackfillLeavesToIt|TestTheStartsDeletionRecoveryMakesTheSummaryOfACutItCannotFinish|TestTheStartsRetryMakesNoSummaryWhileALiveCutIsPending|TestTheSummaryRoutesAnswerTheirStart|TestWithSummariesOffTheDeletionRecoveryMakesThePendingSummaryOfACutItDoesNotOwn)$'
STO_NEW='^(TestAClaimACutRefusesLeavesNothingHeld|TestAClaimWritesOnce|TestAFailedRestoreKeepsNoAudioAndItsReason|TestAFailedTranscriptionStartsTheSummaryOfTheLiveText|TestAKeptRecordingThatOwesARefinementStartsIt|TestARefinementStartIsRefusedWhileTheRefinementRuns|TestARefinementStartNeedsARefinementOwed|TestARefinementStartReplacesTheAutomaticRetrysMark|TestARefinementStartTakesARunningSummary|TestARestoreOnAUnitThatRefinesNothingTakesNoAttempt|TestARowFromBeforeTheMarkIsARecordingThatStarted|TestAStartMovesNoDeliveryState|TestASummaryRunningAtATitleEditKeepsTheEdit|TestASummaryWriteUnderAnOlderAttemptChangesNothing|TestAZeroClaimWritesNothing|TestAnAttemptCutOffInItsRestoreIsOwedARetry|TestAnExhaustedRetryCutOffInItsRestoreWarnsWithItsReason|TestAnOwnerNumberDecreaseRaises|TestDropRefinementResumeWarnsOfARetryThatCannotRun|TestEachClaimMethodLandsOnlyUnderTheCurrentClaim|TestEndSessionEndsOnlyAnActiveSession|TestEveryClaimWriteRefusesAStaleOrZeroClaim|TestFillEmptyTitleFillsOnlyAnEmptyTitleOfTheTextItRead|TestGCTakesNoRecordingFromAHeldSession|TestRefinementWarningsListExactlyTheRowsThatWarn|TestTheSessionsTableGainsTheOwnerColumns|TestTheStructuredRepairComparesTheTextItRead)$'
SES_NEW='^(TestAClaimThatFailsLeavesTheRefinementOwed|TestACrashBetweenTheEndsWriteAndTheClaimLeavesTheRefinementOwed|TestAFailedEndThatKeepsTheSessionSealedStoresNoWords|TestAFailedStartDiscardsTheSession|TestAFailedSummarySendsTheRepairedSummaryItKeeps|TestAFlushInAPhaseNoCaseNamesPanicsAndStoresNothing|TestAKeptRecordingLeavesTheRefinementItMakesPendingOwed|TestALaterRefinementWaitsUntilTheSealedHookReportsTheLinesSealed|TestAMeetingWhoseStartIsUnderWayNamesNoSession|TestAMergeLeavesTheRefinementItMakesPendingOwed|TestANewerFailureSurvivesAnOlderSuccessfulRefinement|TestARefinementClaimForAnotherSessionIsRefused|TestARefinementThatWaitsForTheSealedHookIsMarkedWhenItsWaitBegins|TestARefinementTheStopFindsWaitingForTheSealedHookDoesNotStart|TestARefinementWaitsUntilTheSealedHookReportsTheLinesSealed|TestARefinementWhoseMarkCannotBeWrittenWritesNothing|TestARefusedAppendLeavesNoStampPending|TestARestoreForARetryLeavesTheRefinementItMakesPendingOwed|TestARestoreTheStopCutOffIsNotRecordedFailed|TestARetryThatOvertakesAnAttemptBetweenItsSealAndItsClaimRunsOnce|TestASessionWithNoWordsIsSummarizedEmptyWithNoModelCall|TestASupersededAttemptLeavesNoOwedMarkAfterANewerCompletion|TestAWriteOwesARefinementOnlyWhenTheUnitRefinesRecordings|TestAnEndAnnouncesItsEndOnceBeforeTheSealedHook|TestAnEndOwesTheNextStartARefinementOnlyWhenItHasOne|TestAnEndThatFailedAfterTheRecordingClosedIsItsOwnPhase|TestAnEndThatLostItsRefinementMakesNoSummarizerCall|TestAnEndTheStopRefusedIsOwedThoughItsFirstWriteFailed|TestAnEndWhoseRefinementOutlastsTheWaitSummarizesItsLiveText|TestAnEndsUnsealedWarningSaysWhatFollows|TestAnOlderAttemptsSummaryCannotReplaceANewerAttemptsSummary|TestAnOlderRefinementAttemptWhoseMarkFailedAnnouncesNoFailure|TestAnOlderRefinementWhoseTranscriptionFailsLeavesANewerOnesTranscript|TestAnOlderRefinementWhoseTranscriptionFailsMakesNoSummary|TestAnOlderSuccessfulRefinementCannotReplaceANewerCompletion|TestAnOvertakenAttemptCallsTheSealedHookNoMore|TestEveryPhaseSwitchNamesEveryPhase|TestRefineSessionReturnsItsOutcome|TestReviewFailedMarkCannotOverwriteACompletedRetry|TestReviewPhaseScopesTerminatesForBuildAlternatives|TestSol2SupersededSummaryDoesNotReleaseNewOwnersStatus|TestTheBuildAlternativesOfAReaderAreEachReadWithTheirOwnConstant|TestTheEarliestPendingAppendIsTheOldestStampNotYetStored|TestTheEndOfARetryClearsTheRecordOfARefinementThatRan|TestTheEndOfARetryKeepsTheMarkOfAPressThatOvertookIt|TestTheMeetingPhaseNamesTheStateOfTheMeeting|TestTheSealedWaitCallsTheHookAtTheWaitsThePlanNames|TestTheSealedWaitLogsThePathThatWaitsAndWhatEndedIt|TestTheStartTakesTheRetryItOwesAfterARetrysRestore|TestTwoRetriesDuringTheSealedWaitRunOneRefinement)$'
SRV_NEW='^(TestAPendingRefinementReadsOffOnAUnitThatDoesNotRefine|TestARefinementReadsOffWithNoControlHooks|TestRetryRefinementAnswersItsStart|TestTheMergeRouteOwesTheRefinementOnlyWhenTheUnitRefines|TestTheSummaryRoutesAnswerTheStartsError)$'
FOCUS='^(TestARetryALiveCutRefusesLeavesNothingHeld|TestRTMergedAwaySessionKeepsItsRetryWarning|TestRTPressDuringTheAutomaticRetrysSealWaitIsLost|TestReviewR10ProbeALiveDeletionUnderAWaitingRetry|TestTheStartsRetryMakesNoSummaryWhileALiveCutIsPending)$'

build() { # name tags pkg
  echo "=== BUILD $1 tags=$2 $3 $(date -u +%H:%M:%SZ)"
  if ! go test -c -race -tags "$2" -o "$bin/$1" "$3"; then
    echo "RESULT build-$1 want=0 exit=build-failed"
    fail=1
    return 1
  fi
  echo "=== BUILT $1 $(date -u +%H:%M:%SZ)"
}

run() { # label want(0|red) bin pkgdir regex count verbose(v|q) [ENV=1 ...]
  local label=$1 want=$2 b=$3 dir=$4 re=$5 count=$6 verbose=$7
  shift 7
  local v=()
  [ "$verbose" = v ] && v=(-test.v)
  echo "=== RUN-START $label env=[$*] $(date -u +%H:%M:%SZ)"
  (cd "$root/$dir" && env "$@" "$bin/$b" -test.run "$re" -test.count "$count" -test.timeout 100m "${v[@]}")
  local code=$?
  echo "RESULT $label want=$want exit=$code $(date -u +%H:%M:%SZ)"
  if [ "$want" = 0 ] && [ "$code" -ne 0 ]; then fail=1; fi
  if [ "$want" = red ] && [ "$code" -eq 0 ]; then fail=1; fi
}

case "$HEAVY_SHARD" in
0)
  build cmdcf callfault ./cmd/ghost-wispr || exit 1
  run base-focus-x3 0 cmdcf cmd/ghost-wispr "$FOCUS" 3 v
  run keepmark-fix-test red cmdcf cmd/ghost-wispr '^TestARetryALiveCutRefusesLeavesNothingHeld$' 1 v REVIEW11_KEEPMARK=1
  run keepmark-probe red cmdcf cmd/ghost-wispr '^TestReviewR10ProbeALiveDeletionUnderAWaitingRetry$' 1 v REVIEW11_KEEPMARK=1
  run noguard-probe red cmdcf cmd/ghost-wispr '^TestReviewR10ProbeALiveDeletionUnderAWaitingRetry$' 1 v REVIEW10_NOGUARD=1
  run noguard-fix-test red cmdcf cmd/ghost-wispr '^TestARetryALiveCutRefusesLeavesNothingHeld$' 1 v REVIEW10_NOGUARD=1
  run unownednosplice-clause-test red cmdcf cmd/ghost-wispr '^TestTheStartsRetryMakesNoSummaryWhileALiveCutIsPending$' 1 v REVIEW10_UNOWNEDNOSPLICE=1
  run r7a-alone red cmdcf cmd/ghost-wispr '^TestRTPressDuringTheAutomaticRetrysSealWaitIsLost$' 1 v REVIEW11_R7A=1
  run r10a-alone red cmdcf cmd/ghost-wispr '^TestRTMergedAwaySessionKeepsItsRetryWarning$' 1 v REVIEW11_R10A=1
  run r7a-beside-new-parallel red cmdcf cmd/ghost-wispr "$CMD_NEW" 1 q REVIEW11_R7A=1
  run r10a-beside-new-parallel red cmdcf cmd/ghost-wispr "$CMD_NEW" 1 q REVIEW11_R10A=1
  ;;
1)
  bash deploy/sherpa/fetch.sh || { echo "RESULT fetch want=0 exit=failed"; exit 1; }
  build cmdkws kws ./cmd/ghost-wispr || exit 1
  run kws-new-parallel-x3 0 cmdkws cmd/ghost-wispr "$CMD_NEW" 3 q
  ;;
2)
  bash deploy/sherpa/fetch.sh || { echo "RESULT fetch want=0 exit=failed"; exit 1; }
  build cmdkwscf kws,callfault ./cmd/ghost-wispr || exit 1
  run kwscf-new-parallel-x3 0 cmdkwscf cmd/ghost-wispr "$CMD_NEW" 3 q
  ;;
3)
  bash deploy/sherpa/fetch.sh || { echo "RESULT fetch want=0 exit=failed"; exit 1; }
  build cmdkws kws ./cmd/ghost-wispr || exit 1
  run kws-full-package-x1 0 cmdkws cmd/ghost-wispr '.' 1 q
  ;;
4)
  build storage "" ./internal/storage || exit 1
  run storage-new-parallel-x3 0 storage internal/storage "$STO_NEW" 3 q
  run storage-full-x1 0 storage internal/storage '.' 1 q
  run storage-keepmark red storage internal/storage '^TestAClaimACutRefusesLeavesNothingHeld$' 1 v REVIEW11_KEEPMARK=1
  run storage-r7a red storage internal/storage '^TestARefinementStartReplacesTheAutomaticRetrysMark$' 1 v REVIEW11_R7A=1
  run storage-r10a red storage internal/storage '^TestRefinementWarningsListExactlyTheRowsThatWarn$' 1 v REVIEW11_R10A=1
  ;;
5)
  build session "" ./internal/session || exit 1
  run session-new-parallel-x3 0 session internal/session "$SES_NEW" 3 q
  run session-full-x3 0 session internal/session '.' 3 q
  ;;
6)
  build server "" ./internal/server || exit 1
  run server-new-parallel-x3 0 server internal/server "$SRV_NEW" 3 q
  run server-full-x1 0 server internal/server '.' 1 q
  ;;
*)
  echo "no shard $HEAVY_SHARD"
  exit 2
  ;;
esac
rm -rf "$bin"
echo "SHARD $HEAVY_SHARD fail=$fail"
exit $fail
