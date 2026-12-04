package main

import (
	"candle/market"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalHistoryReal2020Replay(t *testing.T) {
	if os.Getenv("OPENBAR_HISTORY_LIVE") != "1" { t.Skip("requires official archive") }
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	dbpath := filepath.Join(t.TempDir(), "history.sqlite")
	db, e := market.OpenHistory(dbpath)
	if e != nil { t.Fatal(e) }
	start := time.Date(2020,1,1,0,0,0,0,time.UTC)
	end := start.AddDate(0,1,0)
	sync := market.HistorySync{Store: db, HTTP: &http.Client{Timeout:45*time.Second}, Progress:func(x string){t.Log(x)}}
	if e=sync.Sync(ctx, "ETHUSDT.P", start,end); e!=nil { db.Close(); t.Fatal(e) }
	count,e:=db.CountMinutes(ctx,"ETHUSDT.P",start.UnixMilli(),end.UnixMilli())
	if e!=nil || count!=44640 { db.Close();t.Fatal("January count",count,e) }
	if e=db.Close();e!=nil {t.Fatal(e)}
	db,e=market.OpenHistory(dbpath)
	if e!=nil{t.Fatal(e)}
	defer db.Close()
	a,dir:=customApp(t)
	a.hist=historyState{db:db,offline:true,symbol:"ETHUSDT.P",from:"2020-01-01",to:"2020-01-31"}
	a.symbol="ETHUSDT.P"
	a.interval="1m"
	a.plotW=800
	a.spawn=func(f func()){f()}
	at:=start.AddDate(0,0,15).Add(17*time.Minute).UnixMilli()
	if !a.historySeek(at) || a.historyAt!=at || len(a.bars)==0 { t.Fatal("real indexed seek failed",a.err) }
	tt:=newTester(a,true)
	shot(t,tt,"ETHUSDT-2020-1m-history")
	a.cutAt(barsBefore(a.bars,at)-1)
	a.replayOrder(-1)
	clock,pos:=a.replay.at,a.replay.sim.Pos
	if pos.Side==0{t.Fatal("paper position missing")}
	for _,iv:=range []string{"5m","15m","30m","1h","1m"} {
		a.open("ETHUSDT.P",iv)
		if a.replay.sync!=nil || a.replay.at!=clock || a.replay.sim.Pos.Side!=pos.Side || a.replay.sim.Pos.EntryAt!=pos.EntryAt {t.Fatal("lost replay",iv,a.err)}
		for _,b:=range a.bars{if b.T>=clock{t.Fatal("future bar",iv,b.T)}}
		p,_:=market.ParseInterval(iv)
		b:=a.bars[len(a.bars)-1]
		if b.T+p.Ms()>clock {
			want,e:=db.Partial(ctx,"ETHUSDT.P",b.T,clock)
			if e!=nil || b!=want{t.Fatal("future OHLCV",iv,b,want,e)}
		}
		tt.Frame();tt.Frame()
		shot(t,tt,"ETHUSDT-2020-replay-"+iv)
	}
	a.open("ETHUSDT.P","30m")
	write(t,filepath.Join(dir,"history-smoke.pine"), "//@version=6\nstrategy(\"Local history smoke\", overlay=true)\nif bar_index % 20 == 0\n    strategy.entry(\"L\", strategy.long)\nif bar_index % 20 == 10\n    strategy.close(\"L\")\n")
	files,_:=readScripts(dir,nil)
	a.takeScripts(files,false)
	if findInd(a,"pine:history-smoke")==nil {t.Fatal("Pine strategy not loaded")}
	clock=a.replay.at
	a.historyBacktest()
	if a.hist.btBusy || !strings.Contains(a.hist.btMessage,"1488 bars") || !strings.Contains(a.hist.btMessage,"trades") {t.Fatal("offline backtest",a.hist.btMessage)}
	if a.replay.at!=clock || a.replay.sim.Pos.Side!=pos.Side{t.Fatal("backtest modified replay")}
	t.Log(a.hist.btMessage)
	a.hist.open=true
	a.historyRefresh()
	tt.Frame();tt.Frame()
	shot(t,tt,"ETHUSDT-2020-local-manager")
	t.Log("REAL_2020_OFFLINE_REPLAY_AND_BACKTEST_OK",count)
}
