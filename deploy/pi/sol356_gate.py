import subprocess,os,re,json,sys,pathlib
os.environ['GHOST_WISPR_TEST_TMP_ON_DISK']='1'
shard=int(os.environ.get('HEAVY_SHARD','0'))
suites=[
 ('wire','TestSol356TempDirs|TestSol356RealHTTPWaitDeletes','./internal/voice/tools'),
 ('atomicity-memory','TestSol356TempDirs|TestSol356RealTLSOutputMutexAfterReady|TestSol356DeleteAfterReadyBeforeHTTPWrite|TestSol356RefusedTitleKeptAfterDelete|TestSol356RoomNoDuringActorWaitIsRejudged','./internal/voice/tools'),
 ('earlier-three','TestSol356TempDirs|TestSol356DeleteAfterLastRead|TestSol356PanicLeavesNoPhantomCalls|TestSol356DeleteBeforeFirstRead|TestSol356DeleteDuringActorWait','./internal/voice/tools'),
 ('dispatch-raw','TestSol356DispatchTempDirs|TestSol356RawHTTP1Refusal|TestAnIssueThatIsNotReadyIsNotSent|TestAnIssueSentAgainIsAskedAboutAgain','./internal/dispatch'),
 ('loop','TestTheTestsTempDirsAreWhereTestMainChose|TestADeleteRightAfterTheVoicesCallFilesNothing|TestADeleteWhileACallWaitsForItsSessionFilesNothing|TestSol356KeptDeleteThenNewTitledExchange','./internal/voice'),
 ('P8','TestSol356TempDirs|TestADeleteDuringTheLastReviewFilesNothing','./internal/voice/tools'),
]
def inventory():return sorted(p.name for p in pathlib.Path('/dev/shm').glob('ghost-wispr-test-*') if p.stat().st_uid==os.getuid())
failed=False
for i,(name,pattern,pkg) in enumerate(suites):
 if i%int(os.environ.get('HEAVY_SHARDS','1'))!=shard:continue
 before=inventory();cmd=['go','test','-vet=off','-count=1','-timeout=180s','-v','-run',pattern,pkg]
 print('BEGIN',name,json.dumps(cmd),flush=True);p=subprocess.run(cmd);failed=failed or p.returncode!=0;after=inventory();print('RESULT',json.dumps({'name':name,'rc':p.returncode,'new_shm':sorted(set(after)-set(before))}),flush=True)

sys.exit(1 if failed else 0)
