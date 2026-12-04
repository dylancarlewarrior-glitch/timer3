package market

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const minuteMS int64 = 60000
const historyDay int64 = 86400000

var historySymbolRE = regexp.MustCompile("^[A-Z0-9]{2,32}$")
var ErrHistoryMissing = errors.New("local history is missing or has a gap")

// HistoryStore holds only USD-M Binance perpetual data. The compound key
// explicitly separates exchange, market, symbol and interval.
type HistoryStore struct {
	db *sql.DB
	Path string
}

func HistorySymbol(s string) (string, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, ".P")
	if !historySymbolRE.MatchString(s) { return "", fmt.Errorf("invalid USD-M symbol %q", s) }
	return s, nil
}

func OpenHistory(path string) (*HistoryStore,error) {
	if strings.TrimSpace(path)=="" { return nil, errors.New("empty database path") }
	path,err:=filepath.Abs(path); if err!=nil{return nil,err}
	if err=os.MkdirAll(filepath.Dir(path),0755);err!=nil{return nil,err}
	db,err:=sql.Open("sqlite",path);if err!=nil{return nil,err}
	db.SetMaxOpenConns(1)
	h:=&HistoryStore{db:db,Path:path}
	_,err=db.Exec("PRAGMA busy_timeout=10000; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; CREATE TABLE IF NOT EXISTS history_candle(exchange TEXT NOT NULL, market TEXT NOT NULL, symbol TEXT NOT NULL, iv TEXT NOT NULL, t INTEGER NOT NULL, o REAL NOT NULL,h REAL NOT NULL,l REAL NOT NULL,c REAL NOT NULL,v REAL NOT NULL, PRIMARY KEY(exchange,market,symbol,iv,t)) WITHOUT ROWID; CREATE TABLE IF NOT EXISTS history_archive(url TEXT PRIMARY KEY, sha256 TEXT NOT NULL, imported_at INTEGER NOT NULL); CREATE TABLE IF NOT EXISTS history_funding(exchange TEXT NOT NULL,market TEXT NOT NULL,symbol TEXT NOT NULL,t INTEGER NOT NULL,rate REAL NOT NULL, PRIMARY KEY(exchange,market,symbol,t)) WITHOUT ROWID;")
	if err!=nil { db.Close();return nil,err }
	return h,nil
}

func (h *HistoryStore) Close() error { return h.db.Close() }

var historyIntervals = []string{"1m","3m","5m","15m","30m","1h","2h","4h","6h","8h","12h","1d"}

func HistoryIntervals() []string {return append([]string(nil),historyIntervals...)}

func historySize(iv string) (int64,bool) {
	for _,k:=range historyIntervals {if k==iv {i,ok:=ParseInterval(iv);return i.Ms(),ok}}
	return 0,false
}

func validHistoryBar(b Bar) bool {
	if b.T<=0||b.T%minuteMS!=0||b.O<=0||b.C<=0||b.L<=0||b.V<0||b.H<math.Max(b.O,b.C)||b.L>math.Min(b.O,b.C){return false}
	for _,x:=range []float64{b.O,b.H,b.L,b.C,b.V}{if math.IsNaN(x)||math.IsInf(x,0){return false}}
	return true
}

// PutMinutes atomically imports completed, validated source candles. An
// archive is marked done only after the rows and materialized periods commit.
// Duplicate timestamps are replaced with the source record, never invented.
func (h *HistoryStore) PutMinutes(ctx context.Context,symbol string,bars []Bar,source,checksum string) error {
	sym,err:=HistorySymbol(symbol);if err!=nil{return err}
	if len(bars)==0{return errors.New("empty source candles")}
	if len(bars)>50000{return errors.New("source chunk exceeds 50000 rows")}
	if source!=""&&!regexp.MustCompile("^[0-9a-f]{64}$").MatchString(checksum){return errors.New("invalid archive checksum")}
	lo,hi:=bars[0].T,bars[0].T
	seen:=make(map[int64]Bar,len(bars))
	now:=time.Now().UnixMilli()
	for _,b:=range bars {
		if !validHistoryBar(b)||b.T+minuteMS>now{return fmt.Errorf("invalid or incomplete source candle at %d",b.T)}
		if old,ok:=seen[b.T];ok&&old!=b{return fmt.Errorf("conflicting duplicate at %d",b.T)}
		seen[b.T]=b;lo=min(lo,b.T);hi=max(hi,b.T)
	}
	tx,err:=h.db.BeginTx(ctx,nil);if err!=nil{return err};defer tx.Rollback()
	st,err:=tx.PrepareContext(ctx,"INSERT INTO history_candle VALUES('binance','um',?,'1m',?,?,?,?,?,?) ON CONFLICT(exchange,market,symbol,iv,t) DO UPDATE SET o=excluded.o,h=excluded.h,l=excluded.l,c=excluded.c,v=excluded.v")
	if err!=nil{return err}
	defer st.Close()
	for _,b:=range seen{if _,err=st.ExecContext(ctx,sym,b.T,b.O,b.H,b.L,b.C,b.V);err!=nil{return err}}
	// Regenerate affected buckets, including buckets crossing imported chunk
	// boundaries. Only exact full groups can be materialized.
	for _,iv:=range historyIntervals[1:] {
		size,_:=historySize(iv);from:=lo/size*size;to:=(hi/size+1)*size
		if _,err=tx.ExecContext(ctx,"DELETE FROM history_candle WHERE exchange='binance' AND market='um' AND symbol=? AND iv=? AND t>=? AND t<?",sym,iv,from,to);err!=nil{return err}
		_,err=tx.ExecContext(ctx,"WITH g AS (SELECT (t/?)*? AS b,MIN(t) AS first_t,MAX(t) AS last_t,MAX(h) AS high,MIN(l) AS low,SUM(v) AS volume,COUNT(*) AS n FROM history_candle WHERE exchange='binance' AND market='um' AND symbol=? AND iv='1m' AND t>=? AND t<? GROUP BY b HAVING n=? AND first_t=b AND last_t=b+?-60000) INSERT INTO history_candle SELECT 'binance','um',?, ?,g.b,f.o,g.high,g.low,z.c,g.volume FROM g JOIN history_candle f ON f.exchange='binance' AND f.market='um' AND f.symbol=? AND f.iv='1m' AND f.t=g.first_t JOIN history_candle z ON z.exchange='binance' AND z.market='um' AND z.symbol=? AND z.iv='1m' AND z.t=g.last_t",size,size,sym,from,to,size/minuteMS,size,sym,iv,sym,sym)
		if err!=nil{return err}
	}
	if source!="" {_,err=tx.ExecContext(ctx,"INSERT OR REPLACE INTO history_archive VALUES(?,?,?)",source,checksum,now);if err!=nil{return err}}
	return tx.Commit()
}

func (h *HistoryStore) ArchiveDone(ctx context.Context,source string) (bool,error) {
	var n int;err:=h.db.QueryRowContext(ctx,"SELECT COUNT(*) FROM history_archive WHERE url=?",source).Scan(&n)
	return n==1,err
}

type HistoryFunding struct{ T int64; Rate float64 }

func (h *HistoryStore) PutFunding(ctx context.Context,symbol string,rates []HistoryFunding,source,checksum string) error {
	sym,err:=HistorySymbol(symbol);if err!=nil{return err}
	if len(rates)==0{return errors.New("empty funding archive")}
	if source!=""&&!regexp.MustCompile("^[0-9a-f]{64}$").MatchString(checksum){return errors.New("invalid archive checksum")}
	tx,err:=h.db.BeginTx(ctx,nil);if err!=nil{return err};defer tx.Rollback()
	st,err:=tx.PrepareContext(ctx,"INSERT OR REPLACE INTO history_funding VALUES('binance','um',?,?,?)");if err!=nil{return err};defer st.Close()
	for _,r:=range rates{
		if r.T<=0||r.T>time.Now().UnixMilli()||math.IsNaN(r.Rate)||math.IsInf(r.Rate,0){return fmt.Errorf("invalid funding at %d",r.T)}
		if _,err=st.ExecContext(ctx,sym,r.T,r.Rate);err!=nil{return err}
	}
	if source!="" {if _,err=tx.ExecContext(ctx,"INSERT OR REPLACE INTO history_archive VALUES(?,?,?)",source,checksum,time.Now().UnixMilli());err!=nil{return err}}
	return tx.Commit()
}

func (h *HistoryStore) FundingRange(ctx context.Context,symbol string,from,to int64)([]HistoryFunding,error){
	sym,err:=HistorySymbol(symbol);if err!=nil{return nil,err}
	rows,err:=h.db.QueryContext(ctx,"SELECT t,rate FROM history_funding WHERE exchange='binance' AND market='um' AND symbol=? AND t>=? AND t<? ORDER BY t",sym,from,to);if err!=nil{return nil,err};defer rows.Close()
	out:=[]HistoryFunding{}
	for rows.Next(){var r HistoryFunding;if err=rows.Scan(&r.T,&r.Rate);err!=nil{return nil,err};out=append(out,r)}
	return out,rows.Err()
}

type HistoryStats struct {
	Interval string
	Count,First,Last,Missing int64
}
func (h *HistoryStore) Stats(ctx context.Context,symbol string)([]HistoryStats,error){
	sym,err:=HistorySymbol(symbol);if err!=nil{return nil,err}
	out:=[]HistoryStats{}
	for _,iv:=range historyIntervals{
		var x HistoryStats;x.Interval=iv
		err=h.db.QueryRowContext(ctx,"SELECT COUNT(*),COALESCE(MIN(t),0),COALESCE(MAX(t),0) FROM history_candle WHERE exchange='binance' AND market='um' AND symbol=? AND iv=?",sym,iv).Scan(&x.Count,&x.First,&x.Last)
		if err!=nil{return nil,err}
		size,_:=historySize(iv);if x.Count>0{x.Missing=(x.Last-x.First)/size+1-x.Count};out=append(out,x)
	}
	return out,nil
}

func (h *HistoryStore) CountMinutes(ctx context.Context,symbol string,from,to int64)(int64,error){
	sym,err:=HistorySymbol(symbol);if err!=nil{return 0,err}
	var n int64;err=h.db.QueryRowContext(ctx,"SELECT COUNT(*) FROM history_candle WHERE exchange='binance' AND market='um' AND symbol=? AND iv='1m' AND t>=? AND t<?",sym,from,to).Scan(&n)
	return n,err
}

// Range returns only fully completed candles in [from,to), bounded by limit.
// The upper bound is exclusive: no future OHLCV may escape replay.
func (h *HistoryStore) Range(ctx context.Context,symbol,iv string,from,to int64,limit int)([]Bar,error){
	sym,err:=HistorySymbol(symbol);if err!=nil{return nil,err}
	size,ok:=historySize(iv);if !ok{return nil,fmt.Errorf("unsupported cached interval %s",iv)}
	if limit<1||limit>50000||to<from{return nil,errors.New("invalid history range")}
	rows,err:=h.db.QueryContext(ctx,"SELECT t,o,h,l,c,v FROM history_candle WHERE exchange='binance' AND market='um' AND symbol=? AND iv=? AND t>=? AND t<=? ORDER BY t LIMIT ?",sym,iv,from,to-size,limit)
	if err!=nil{return nil,err};defer rows.Close()
	return readHistoryRows(rows)
}
func readHistoryRows(rows *sql.Rows)([]Bar,error){
	out:=[]Bar{}
	for rows.Next(){var b Bar;if err:=rows.Scan(&b.T,&b.O,&b.H,&b.L,&b.C,&b.V);err!=nil{return nil,err};out=append(out,b)}
	return out,rows.Err()
}

// Page uses an index seek, not a walk from the latest exchange page. It
// returns only a contiguous suffix, so missing history is never bridged.
func (h *HistoryStore) Page(ctx context.Context,symbol,iv string,end int64,limit int)([]Bar,error){
	sym,err:=HistorySymbol(symbol);if err!=nil{return nil,err}
	size,ok:=historySize(iv);if !ok{return nil,fmt.Errorf("unsupported cached interval %s",iv)}
	if limit<1||limit>50000{return nil,errors.New("invalid history page")}
	latest:=end<=0
	if latest{end=time.Now().UnixMilli()}
	rows,err:=h.db.QueryContext(ctx,"SELECT t,o,h,l,c,v FROM history_candle WHERE exchange='binance' AND market='um' AND symbol=? AND iv=? AND t<=? ORDER BY t DESC LIMIT ?",sym,iv,end,limit)
	if err!=nil{return nil,err};defer rows.Close()
	out,err:=readHistoryRows(rows);if err!=nil{return nil,err}
	if len(out)==0{return nil,ErrHistoryMissing}
	if !latest&&out[0].T!=end/size*size{return nil,ErrHistoryMissing}
	n:=1;for n<len(out)&&out[n-1].T-out[n].T==size{n++}
	out=out[:n];for i,j:=0,len(out)-1;i<j;i,j=i+1,j-1{out[i],out[j]=out[j],out[i]}
	return out,nil
}

// Window loads a bounded, contiguous chart segment around a UTC cursor.
// It may include hidden future bars; the replay UI must cut at the cursor.
func (h *HistoryStore) Window(ctx context.Context,symbol,iv string,at int64,before,after int)([]Bar,error){
	size,ok:=historySize(iv);if !ok||before<1||after<1||before+after+1>50000{return nil,errors.New("invalid history window")}
	bucket:=at/size*size
	prior,err:=h.Page(ctx,symbol,iv,bucket-size,before);if err!=nil{return nil,err}
	next,err:=h.Range(ctx,symbol,iv,bucket,bucket+int64(after+1)*size,after+1);if err!=nil{return nil,err}
	if len(next)==0||next[0].T!=bucket{return nil,ErrHistoryMissing}
	n:=1;for n<len(next)&&next[n].T-next[n-1].T==size{n++}
	return append(prior,next[:n]...),nil
}

// Partial aggregates only completed minutes strictly before at, rejecting
// holes and unaligned cursor values rather than exposing the final candle.
func (h *HistoryStore) Partial(ctx context.Context,symbol string,from,at int64)(Bar,error){
	if from%minuteMS!=0||at%minuteMS!=0||at<=from||at-from>historyDay{return Bar{},ErrHistoryMissing}
	n:=int((at-from)/minuteMS)
	bs,err:=h.Range(ctx,symbol,"1m",from,at,n);if err!=nil{return Bar{},err}
	if len(bs)!=n{return Bar{},ErrHistoryMissing}
	b:=bs[0];for i,x:=range bs{if x.T!=from+int64(i)*minuteMS{return Bar{},ErrHistoryMissing};if i>0{b.H=max(b.H,x.H);b.L=min(b.L,x.L);b.C=x.C;b.V+=x.V}}
	return b,nil
}
