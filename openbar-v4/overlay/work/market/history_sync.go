package market

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var errHistory404=errors.New("archive unavailable")

type HistorySync struct {
	Store *HistoryStore
	HTTP *http.Client
	ArchiveBase, RESTBase string
	Progress func(string)
}
func (s HistorySync) log(m string){if s.Progress!=nil{s.Progress(m)}}
func (s HistorySync) archiveBase()string{if s.ArchiveBase!=""{return strings.TrimRight(s.ArchiveBase,"/")};return "https://data.binance.vision/data/futures/um"}
func (s HistorySync) restBase()string{if s.RESTBase!=""{return strings.TrimRight(s.RESTBase,"/")};return perpREST}
func (s HistorySync) fetch(ctx context.Context,u string,limit int64)([]byte,error){
	c:=s.HTTP;if c==nil{c=&http.Client{Timeout:60*time.Second}}
	var last error
	for i:=0;i<3;i++{
		req,e:=http.NewRequestWithContext(ctx,"GET",u,nil);if e!=nil{return nil,e}
		resp,e:=c.Do(req)
		if e==nil{
			data,readErr:=io.ReadAll(io.LimitReader(resp.Body,limit+1));resp.Body.Close()
			if resp.StatusCode==404{return nil,errHistory404}
			if resp.StatusCode==200&&readErr==nil&&int64(len(data))<=limit{return data,nil}
			last=fmt.Errorf("HTTP %d or oversized/incomplete response: %s",resp.StatusCode,u)
			if resp.StatusCode>=400&&resp.StatusCode<500&&resp.StatusCode!=429{return nil,last}
		}else{last=e}
		select{case <-ctx.Done():return nil,ctx.Err();case <-time.After(time.Duration(i+1)*time.Second):}
	}
	return nil,last
}
func (s HistorySync) verifiedCSV(ctx context.Context,u string)([][]string,string,error){
	cs,e:=s.fetch(ctx,u+".CHECKSUM",4096);if e!=nil{return nil,"",e}
	fields:=strings.Fields(string(cs));if len(fields)==0{return nil,"",errors.New("empty checksum")}
	hash:=strings.ToLower(fields[0]);if len(hash)!=64{return nil,"",errors.New("invalid checksum")}
	if _,e=hex.DecodeString(hash);e!=nil{return nil,"",e}
	raw,e:=s.fetch(ctx,u,32<<20);if e!=nil{return nil,"",e}
	sum:=sha256.Sum256(raw);if hex.EncodeToString(sum[:])!=hash{return nil,"",errors.New("SHA256 mismatch: "+u)}
	z,e:=zip.NewReader(bytes.NewReader(raw),int64(len(raw)));if e!=nil{return nil,"",e}
	var file *zip.File
	for _,f:=range z.File{if !f.FileInfo().IsDir()&&strings.HasSuffix(strings.ToLower(f.Name),".csv"){if file!=nil{return nil,"",errors.New("multiple CSV files")};file=f}}
	if file==nil||file.UncompressedSize64>64<<20{return nil,"",errors.New("missing or oversized CSV")}
	f,e:=file.Open();if e!=nil{return nil,"",e};defer f.Close()
	cr:=csv.NewReader(io.LimitReader(f,64<<20));cr.FieldsPerRecord=-1
	rows:=[][]string{}
	for {if e=ctx.Err();e!=nil{return nil,"",e};r,e:=cr.Read();if e==io.EOF{break};if e!=nil{return nil,"",e};rows=append(rows,r);if len(rows)>50001{return nil,"",errors.New("too many archive records")}}
	return rows,hash,nil
}
func archiveBars(rows [][]string,from,to int64)([]Bar,error){
	out:=[]Bar{}
	for i,r:=range rows {
		if i==0&&len(r)>0&&(r[0]=="open_time"||r[0]=="openTime"){continue}
		if len(r)<7{return nil,errors.New("short candle CSV row")}
		t,e:=strconv.ParseInt(r[0],10,64);if e!=nil{return nil,e}
		ct,e:=strconv.ParseInt(r[6],10,64);if e!=nil{return nil,e}
		if t<from||t>=to||ct!=t+minuteMS-1{return nil,fmt.Errorf("archive candle outside expected period: %d",t)}
		b:=Bar{T:t};for j,p:=range []*float64{&b.O,&b.H,&b.L,&b.C,&b.V}{*p,e=strconv.ParseFloat(r[j+1],64);if e!=nil{return nil,e}}
		if !validHistoryBar(b){return nil,fmt.Errorf("invalid OHLCV at %d",t)}
		out=append(out,b)
	}
	return out,nil
}
func (s HistorySync) candleArchive(ctx context.Context,sym,kind,date string,from,to int64)error{
	u:=fmt.Sprintf("%s/%s/klines/%s/1m/%s-1m-%s.zip",s.archiveBase(),kind,sym,sym,date)
	done,e:=s.Store.ArchiveDone(ctx,u);if e!=nil{return e};if done{return nil}
	rows,sha,e:=s.verifiedCSV(ctx,u);if e!=nil{return e}
	bs,e:=archiveBars(rows,from,to);if e!=nil{return e}
	return s.Store.PutMinutes(ctx,sym,bs,u,sha)
}
func (s HistorySync) fundingArchive(ctx context.Context,sym,date string,from,to int64)error{
	u:=fmt.Sprintf("%s/monthly/fundingRate/%s/%s-fundingRate-%s.zip",s.archiveBase(),sym,sym,date)
	done,e:=s.Store.ArchiveDone(ctx,u);if e!=nil||done{return e}
	rows,sha,e:=s.verifiedCSV(ctx,u);if e!=nil{return e}
	out:=[]HistoryFunding{}
	for i,r:=range rows{
		if i==0&&len(r)>0&&(r[0]=="calc_time"||r[0]=="funding_time"||r[0]=="fundingTime"){continue}
		if len(r)<3{return errors.New("short funding CSV")}
		t,e:=strconv.ParseInt(r[0],10,64);if e!=nil{return e}
		rate,e:=strconv.ParseFloat(r[2],64);if e!=nil{return e}
		if t<from||t>=to{return fmt.Errorf("funding timestamp outside month: %d",t)}
		out=append(out,HistoryFunding{t,rate})
	}
	return s.Store.PutFunding(ctx,sym,out,u,sha)
}
func (s HistorySync) Onboard(ctx context.Context,symbol string)(int64,error){
	sym,e:=HistorySymbol(symbol);if e!=nil{return 0,e}
	raw,e:=s.fetch(ctx,s.restBase()+"/fapi/v1/exchangeInfo",16<<20);if e!=nil{return 0,e}
	var v struct{Symbols []struct{Symbol string;ContractType string;OnboardDate int64}}
	if e=json.Unmarshal(raw,&v);e!=nil{return 0,e}
	for _,x:=range v.Symbols{if x.Symbol==sym&&(x.ContractType=="PERPETUAL"||x.ContractType=="TRADIFI_PERPETUAL")&&x.OnboardDate>0{return x.OnboardDate,nil}}
	return 0,fmt.Errorf("perpetual listing date unavailable for %s; supply explicit UTC start",sym)
}
func (s HistorySync) restMinutes(ctx context.Context,sym string,from,to int64)error{
	for from<to{
		end:=min(to,from+1500*minuteMS)
		q:=url.Values{"symbol":{sym},"interval":{"1m"},"startTime":{strconv.FormatInt(from,10)},"endTime":{strconv.FormatInt(end-1,10)},"limit":{"1500"}}
		raw,e:=s.fetch(ctx,s.restBase()+"/fapi/v1/klines?"+q.Encode(),4<<20);if e!=nil{return e}
		bs,e:=parseKlines(raw);if e!=nil{return e}
		keep:=[]Bar{};for _,b:=range bs{if b.T>=from&&b.T<end&&b.T+minuteMS<=to{keep=append(keep,b)}}
		if len(keep)>0{if e=s.Store.PutMinutes(ctx,sym,keep,"","");e!=nil{return e}}
		from=end
	}
	return nil
}
func (s HistorySync) restFunding(ctx context.Context,sym string,from,to int64)error{
	for from<to{
		q:=url.Values{"symbol":{sym},"startTime":{strconv.FormatInt(from,10)},"endTime":{strconv.FormatInt(to-1,10)},"limit":{"1000"}}
		raw,e:=s.fetch(ctx,s.restBase()+"/fapi/v1/fundingRate?"+q.Encode(),2<<20);if e!=nil{return e}
		var rr []struct{FundingTime int64;FundingRate string}
		if e=json.Unmarshal(raw,&rr);e!=nil{return e};if len(rr)==0{return nil}
		rates:=[]HistoryFunding{};last:=from-1
		for _,r:=range rr{
			if r.FundingTime<from||r.FundingTime>=to||r.FundingTime<=last{return errors.New("unordered funding page")}
			x,e:=strconv.ParseFloat(r.FundingRate,64);if e!=nil{return e}
			rates=append(rates,HistoryFunding{r.FundingTime,x});last=r.FundingTime
		}
		if e=s.Store.PutFunding(ctx,sym,rates,"","");e!=nil{return e}
		if len(rr)<1000{return nil};from=last+1
	}
	return nil
}

// Sync downloads monthly archives first, then only missing daily ranges and
// REST gaps. Cancellation is safe: committed archives survive and are skipped.
func (s HistorySync) Sync(ctx context.Context,symbol string,from,to time.Time)error{
	sym,e:=HistorySymbol(symbol);if e!=nil{return e}
	now:=time.Now().UTC().Truncate(time.Minute);to=to.UTC();if to.After(now){to=now}
	if from.IsZero(){t,e:=s.Onboard(ctx,sym);if e!=nil{return e};from=time.UnixMilli(t)}
	from=from.UTC().Truncate(time.Minute);to=to.Truncate(time.Minute)
	if !from.Before(to){return errors.New("empty download range")}
	startMonth:=time.Date(from.Year(),from.Month(),1,0,0,0,0,time.UTC)
	failures:=0;var firstErr error
	record:=func(e error){if e!=nil{failures++;if firstErr==nil{firstErr=e};s.log(e.Error())}}
	for m:=startMonth;m.Before(to);m=m.AddDate(0,1,0){
		if e=ctx.Err();e!=nil{return e}
		nm:=m.AddDate(0,1,0);lo,hi:=max(m.UnixMilli(),from.UnixMilli()),min(nm.UnixMilli(),to.UnixMilli())
		s.log(sym+" "+m.Format("2006-01"))
		if !nm.After(now){
			e=s.candleArchive(ctx,sym,"monthly",m.Format("2006-01"),m.UnixMilli(),nm.UnixMilli())
			if e!=nil&&!errors.Is(e,errHistory404){record(e)}
			e=s.fundingArchive(ctx,sym,m.Format("2006-01"),m.UnixMilli(),nm.UnixMilli())
			if errors.Is(e,errHistory404){record(s.restFunding(ctx,sym,lo,hi))}else if e!=nil{record(e)}
		}else{record(s.restFunding(ctx,sym,lo,hi))}
		for d:=time.UnixMilli(lo).UTC().Truncate(24*time.Hour);d.UnixMilli()<hi;d=d.AddDate(0,0,1){
			if e=ctx.Err();e!=nil{return e}
			nd:=d.AddDate(0,0,1);a,b:=max(lo,d.UnixMilli()),min(hi,nd.UnixMilli())
			n,e:=s.Store.CountMinutes(ctx,sym,a,b);if e!=nil{return e}
			if n==(b-a)/minuteMS{continue}
			if !nd.After(now){
				e=s.candleArchive(ctx,sym,"daily",d.Format("2006-01-02"),d.UnixMilli(),nd.UnixMilli())
				if e!=nil&&!errors.Is(e,errHistory404){record(e)}
			}
			n,e=s.Store.CountMinutes(ctx,sym,a,b);if e!=nil{return e}
			if n!=(b-a)/minuteMS{record(s.restMinutes(ctx,sym,a,b))}
			n,e=s.Store.CountMinutes(ctx,sym,a,b);if e!=nil{return e}
			if n!=(b-a)/minuteMS{record(fmt.Errorf("%s missing %d minutes",d.Format("2006-01-02"),(b-a)/minuteMS-n))}
		}
	}
	if failures>0{return fmt.Errorf("%d download/integrity issues; first: %w",failures,firstErr)}
	return ctx.Err()
}
