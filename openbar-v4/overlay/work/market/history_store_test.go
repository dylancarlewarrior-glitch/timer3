package market

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func historyFixture(t *testing.T, n int)(*HistoryStore,int64,[]Bar){
	t.Helper()
	h,e:=OpenHistory(filepath.Join(t.TempDir(),"bars.sqlite"));if e!=nil{t.Fatal(e)}
	t.Cleanup(func(){h.Close()})
	start:=time.Date(2020,1,1,0,0,0,0,time.UTC).UnixMilli()
	bs:=make([]Bar,n)
	for i:=range bs{p:=100+float64(i);bs[i]=Bar{T:start+int64(i)*60000,O:p,H:p+2,L:p-1,C:p+1,V:1}}
	return h,start,bs
}
func TestHistoryPersistentAggregation(t *testing.T){
	ctx:=context.Background();h,start,bs:=historyFixture(t,120)
	if e:=h.PutMinutes(ctx,"ETHUSDT.P",bs,"archive",fmt.Sprintf("%064d",1));e!=nil{t.Fatal(e)}
	ok,e:=h.ArchiveDone(ctx,"archive");if e!=nil||!ok{t.Fatal(ok,e)}
	for _,iv:=range []string{"1m","3m","5m","15m","30m","1h","2h"}{
		size,_:=historySize(iv);got,e:=h.Range(ctx,"ETHUSDT.P",iv,start,start+120*60000,1000)
		if e!=nil||len(got)!=int(120*60000/size){t.Fatalf("%s: %d %v",iv,len(got),e)}
		n:=int(size/60000);want:=Bar{T:start,O:100,H:float64(101+n),L:99,C:float64(100+n),V:float64(n)}
		if got[0]!=want{t.Fatalf("%s got %+v want %+v",iv,got[0],want)}
	}
	got,e:=h.Partial(ctx,"ETHUSDT.P",start,start+3*60000);if e!=nil||got.C!=103||got.H!=104||got.V!=3{t.Fatal(got,e)}
	r,e:=h.Range(ctx,"ETHUSDT.P","15m",start,start+14*60000,10);if e!=nil||len(r)!=0{t.Fatal("future leak",r,e)}
	win,e:=h.Window(ctx,"ETHUSDT.P","5m",start+60*60000,3,4);if e!=nil||len(win)!=8||win[3].T!=start+60*60000{t.Fatal(win,e)}
	if e=h.PutFunding(ctx,"ETHUSDT.P",[]HistoryFunding{{start,.0001}},"","");e!=nil{t.Fatal(e)}
	if e=h.Close();e!=nil{t.Fatal(e)}
	reopened,e:=OpenHistory(h.Path);if e!=nil{t.Fatal(e)};defer reopened.Close()
	p,e:=reopened.Page(ctx,"ETHUSDT.P","15m",start+119*60000,8);if e!=nil||len(p)!=8{t.Fatal(p,e)}
	f,e:=reopened.FundingRange(ctx,"ETHUSDT.P",start,start+1);if e!=nil||len(f)!=1||f[0].Rate!=.0001{t.Fatal(f,e)}
	if _,e=reopened.Page(ctx,"BTCUSDT.P","1m",start+60000,1);!errors.Is(e,ErrHistoryMissing){t.Fatal("symbol separation",e)}
}
func TestHistoryGapRepairAndAtomicity(t *testing.T){
	ctx:=context.Background();h,start,bs:=historyFixture(t,15)
	in:=append(append([]Bar{},bs[:4]...),bs[5:]...)
	if e:=h.PutMinutes(ctx,"ETHUSDT",in,"","");e!=nil{t.Fatal(e)}
	r,e:=h.Range(ctx,"ETHUSDT","5m",start,start+15*60000,10);if e!=nil||len(r)!=2||r[0].T!=start+5*60000{t.Fatal(r,e)}
	if _,e=h.Partial(ctx,"ETHUSDT",start,start+5*60000);!errors.Is(e,ErrHistoryMissing){t.Fatal("gap leaked",e)}
	p,e:=h.Page(ctx,"ETHUSDT","1m",start+14*60000,15);if e!=nil||len(p)!=10{t.Fatal(p,e)}
	if e=h.PutMinutes(ctx,"ETHUSDT",bs[4:5],"","");e!=nil{t.Fatal(e)}
	r,e=h.Range(ctx,"ETHUSDT","5m",start,start+15*60000,10);if e!=nil||len(r)!=3{t.Fatal(r,e)}
	invalid:=append([]Bar{},bs...);invalid[2].H=1
	if e=h.PutMinutes(ctx,"ETHUSDT",invalid,"bad",fmt.Sprintf("%064d",1));e==nil{t.Fatal("invalid accepted")}
	if done,e:=h.ArchiveDone(ctx,"bad");e!=nil||done{t.Fatal(done,e)}
	r2,e:=h.Range(ctx,"ETHUSDT","5m",start,start+15*60000,10);if e!=nil||!reflect.DeepEqual(r,r2){t.Fatal("atomic import",r2,e)}
}
func TestHistoryArchiveChecksumAndResume(t *testing.T){
	ctx:=context.Background();h,start,_:=historyFixture(t,1)
	var b bytes.Buffer
	z:=zip.NewWriter(&b);w,e:=z.Create("ETHUSDT-1m-2020-01.csv");if e!=nil{t.Fatal(e)}
	fmt.Fprintf(w,"open_time,open,high,low,close,volume,close_time\n%d,100,102,99,101,5,%d\n",start,start+59999)
	if e=z.Close();e!=nil{t.Fatal(e)}
	raw:=b.Bytes();sum:=sha256.Sum256(raw);good:=hex.EncodeToString(sum[:]);hash:=good;calls:=0
	srv:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){calls++;if filepath.Ext(r.URL.Path)==".CHECKSUM"{fmt.Fprintln(w,hash+"  test.zip")}else{w.Write(raw)}}));defer srv.Close()
	s:=HistorySync{Store:h,HTTP:srv.Client(),ArchiveBase:srv.URL}
	hash=fmt.Sprintf("%064d",0)
	if e=s.candleArchive(ctx,"ETHUSDT","monthly","2020-01",start,start+31*historyDay);e==nil{t.Fatal("checksum mismatch accepted")}
	hash=good
	if e=s.candleArchive(ctx,"ETHUSDT","monthly","2020-01",start,start+31*historyDay);e!=nil{t.Fatal(e)}
	n:=calls
	if e=s.candleArchive(ctx,"ETHUSDT","monthly","2020-01",start,start+31*historyDay);e!=nil||calls!=n{t.Fatal("resume downloaded again",calls,n,e)}
}
func TestHistoryActual2020(t *testing.T){
	if os.Getenv("OPENBAR_HISTORY_LIVE")!="1"{t.Skip("requires official archive network")}
	ctx,cancel:=context.WithTimeout(context.Background(),3*time.Minute);defer cancel()
	h,start,_:=historyFixture(t,1)
	s:=HistorySync{Store:h,HTTP:&http.Client{Timeout:45*time.Second}}
	end:=start+31*historyDay
	if e:=s.candleArchive(ctx,"ETHUSDT","monthly","2020-01",start,end);e!=nil{t.Fatal(e)}
	n,e:=h.CountMinutes(ctx,"ETHUSDT",start,end);if e!=nil||n<40000{t.Fatalf("only %d January 2020 candles: %v",n,e)}
	for _,iv:=range []string{"1m","5m","15m","30m","1h"}{
		got,e:=h.Window(ctx,"ETHUSDT",iv,start+15*historyDay,300,300);if e!=nil||len(got)<301{t.Fatal(iv,len(got),e)}
		if iv=="1m"{continue}
		u:=fmt.Sprintf("%s/monthly/klines/ETHUSDT/%s/ETHUSDT-%s-2020-01.zip",s.archiveBase(),iv,iv)
		rows,_,e:=s.verifiedCSV(ctx,u);if e!=nil{t.Fatal(e)}
		size,_:=historySize(iv);m:=map[int64]Bar{}
		for _,r:=range rows{if len(r)<7{continue};var ts int64;var o,hh,l,c,v float64
			if _,e:=fmt.Sscan(r[0],&ts);e!=nil{continue};fmt.Sscan(r[1],&o);fmt.Sscan(r[2],&hh);fmt.Sscan(r[3],&l);fmt.Sscan(r[4],&c);fmt.Sscan(r[5],&v)
			m[ts]=Bar{T:ts,O:o,H:hh,L:l,C:c,V:v}}
		checked:=0
		for _,b:=range got{if b.T+size>end{continue};x,ok:=m[b.T];if !ok{t.Fatalf("%s missing official bar %d",iv,b.T)};d:=b.V-x.V;if d<0{d=-d};if b.O!=x.O||b.H!=x.H||b.L!=x.L||b.C!=x.C||d>1e-5*max(1.,x.V){t.Fatalf("%s mismatch %+v %+v",iv,b,x)};checked++}
		t.Logf("official %s comparison: %d candles",iv,checked)
	}
	t.Logf("January 2020 ETHUSDT 1m rows: %d",n)
	if e:=s.fundingArchive(ctx,"ETHUSDT","2020-01",start,end);e!=nil{t.Fatal(e)}
	rates,e:=h.FundingRange(ctx,"ETHUSDT",start,end);if e!=nil||len(rates)==0{t.Fatal("no historical funding",e)}
	t.Logf("actual January 2020 funding rows: %d",len(rates))
}
