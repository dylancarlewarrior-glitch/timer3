"""四象交易系统：离线模拟执行核心 v0.1。无交易所写接口，无密钥。

所有金额为 Decimal；一个账户只有一个独立头寸。
单进程、单写者。信号/成交由调用方传入，禁止把它当作实时交易程序。
"""
from dataclasses import dataclass, asdict
from decimal import Decimal, InvalidOperation
from pathlib import Path
import json, os, tempfile
from threading import RLock

D = Decimal
def dec(x):
    v = D(str(x))
    if not v.is_finite():
        raise ValueError("nonfinite amount")
    return v

CONFIG = {
    "DoubleRetest": ("ETHUSDT", "300", "1"),
    "Shadow": ("ETHUSDT", "300", "3"),
    "TrendHunter": ("ETHUSDT", "300", "3"),
    "WilliamsShort": ("MANTAUSDT", "100", "2"),
}

@dataclass
class Sleeve:
    symbol: str
    cash: str
    leverage: str
    side: int = 0
    qty: str = "0"
    entry: str = "0"
    before: str = "0"
    peak: str = "0"
    dd: str = "0"
    frozen: bool = False
    opens: int = 0
    closes: int = 0
    last_ts: int = -1
    last_exit_ts: int = -1
    last_funding_ts: int = -1

class PaperBook:
    def __init__(self, path, fee="0.0005", slip="0.0002"):
        self.path = Path(path)
        self.lock = RLock()
        self.fee, self.slip = dec(fee), dec(slip)
        if not (0 <= self.fee < 1 and 0 <= self.slip < 1):
            raise ValueError("invalid cost")
        if self.path.exists():
            self.state = json.loads(self.path.read_text())
            if self.state["schema"] != 1 or self.state["fee"] != str(self.fee) or self.state["slip"] != str(self.slip):
                raise ValueError("state schema or costs mismatch")
        else:
            self.state = {"schema":1,"mode":"PAPER_ONLY","fee":str(self.fee),"slip":str(self.slip),
                          "sleeves":{k:asdict(Sleeve(s,c,l,peak=c)) for k,(s,c,l) in CONFIG.items()},
                          "events":{}}
            self._save(self.state)
        if self.state["mode"] != "PAPER_ONLY" or set(self.state["sleeves"]) != set(CONFIG):
            raise ValueError("invalid state")
    def _save(self, state):
        self.path.parent.mkdir(parents=True,exist_ok=True)
        fd,p = tempfile.mkstemp(dir=self.path.parent,prefix=".paper-")
        try:
            with os.fdopen(fd,"w",encoding="utf-8") as f:
                json.dump(state,f,ensure_ascii=False,sort_keys=True)
                f.flush(); os.fsync(f.fileno())
            os.replace(p,self.path)
        finally:
            if os.path.exists(p): os.unlink(p)
    @staticmethod
    def equity(s,price):
        return dec(s["cash"])+s["side"]*dec(s["qty"])*(price-dec(s["entry"]))
    def _risk(self,s,price):
        eq=self.equity(s,price)
        if s["side"] and eq<=D(".005")*dec(s["qty"])*price:
            s.update(cash="0",side=0,qty="0",entry="0",frozen=True,dd="1",closes=s["closes"]+1)
            return True
        peak=max(dec(s["peak"]),eq)
        s["peak"]=str(peak)
        if peak>0:s["dd"]=str(max(dec(s["dd"]),1-eq/peak))
        return False
    def process(self, event_id, strategy, symbol, ts, action, price, side=0, rate="0"):
        """同步模拟成交。event_id 必须由上游稳定生成。
        同 ID 同内容重试返回原结果；同 ID 不同内容报错。
        各策略事件时间单调；同时间平仓后不得再开仓。
        """
        with self.lock:
            if not isinstance(event_id,str) or not event_id or not isinstance(ts,int) or ts<0:
                raise ValueError("invalid event identity")
            if strategy not in CONFIG or symbol!=CONFIG[strategy][0]:
                raise ValueError("strategy/symbol mismatch")
            px,fr=dec(price),dec(rate)
            if px<=0 or abs(fr)>1 or action not in ("open","close","mark","funding"):
                raise ValueError("invalid event")
            payload=[strategy,symbol,ts,action,str(px),side,str(fr)]
            previous=self.state["events"].get(event_id)
            if previous:
                if previous["payload"]!=payload:raise ValueError("event id collision")
                return previous["result"].copy()
            st=json.loads(json.dumps(self.state)); s=st["sleeves"][strategy]
            if ts<s["last_ts"]:raise ValueError("out-of-order event")
            result={"status":"applied","action":action,"strategy":strategy}
            if action=="close" and s["side"] and self._risk(s,px):
                result["status"]="liquidated"
                s["last_exit_ts"]=ts
            elif action=="open":
                if side not in (-1,1) or (strategy=="WilliamsShort" and side!= -1):
                    raise ValueError("invalid direction")
                if s["frozen"] or s["side"] or dec(s["cash"])<=0 or ts==s.get("last_exit_ts",-1):
                    result["status"]="rejected"
                else:
                    before=dec(s["cash"]);fill=px*(1+side*self.slip);qty=before*dec(s["leverage"])/fill
                    s.update(cash=str(before-qty*fill*self.fee),side=side,qty=str(qty),entry=str(fill),before=str(before),opens=s["opens"]+1)
                    result.update(fill=str(fill),qty=str(qty))
            elif action=="close":
                if s["side"]==0:
                    result["status"]="rejected"
                else:
                    # Require explicit matching position direction. No implicit close-all.
                    if side!=s["side"]:raise ValueError("close side mismatch")
                    qty=dec(s["qty"]);fill=px*(1-side*self.slip)
                    cash=dec(s["cash"])+side*qty*(fill-dec(s["entry"]))-qty*fill*self.fee
                    s.update(cash=str(max(cash,D(0))),side=0,qty="0",entry="0",closes=s["closes"]+1,last_exit_ts=ts)
                    if cash<=0:s.update(frozen=True,dd="1")
                    result.update(fill=str(fill),pnl=str(dec(s["cash"])-dec(s["before"])))
            elif action=="funding":
                if ts==s.get("last_funding_ts",-1):result["status"]="rejected"
                else:
                    if s["side"]:s["cash"]=str(dec(s["cash"])-s["side"]*dec(s["qty"])*px*fr)
                    s["last_funding_ts"]=ts
            if self._risk(s,px):
                result["status"]="liquidated"
                s["last_exit_ts"]=ts
            s["last_ts"]=ts
            result["equity"]=str(self.equity(s,px))
            st["events"][event_id]={"payload":payload,"result":result}
            self._save(st);self.state=st
            return result.copy()
    def rebalance(self,event_id,ts,weights):
        """只在四账户均空仓时允许模拟资金重分配，不强制平仓。"""
        with self.lock:
            if not isinstance(event_id,str) or not event_id or not isinstance(ts,int) or ts<0:
                raise ValueError("invalid event identity")
            if set(weights)!=set(CONFIG):raise ValueError("missing allocation")
            w={k:dec(v) for k,v in weights.items()}
            if any(v<0 for v in w.values()) or sum(w.values())!=1:raise ValueError("weights must sum to 1")
            payload=["rebalance",ts,{k:str(v) for k,v in w.items()}]
            prev=self.state["events"].get(event_id)
            if prev:
                if prev["payload"]!=payload:raise ValueError("event id collision")
                return prev["result"].copy()
            st=json.loads(json.dumps(self.state));ss=st["sleeves"]
            if any(ts<=s["last_ts"] for s in ss.values()):raise ValueError("rebalance timestamp")
            if any(s["side"] or s["frozen"] for s in ss.values()):
                raise ValueError("rebalance requires flat nonfrozen sleeves")
            total=sum(dec(s["cash"]) for s in ss.values())
            for k,s in ss.items():
                # Drawdown metrics must be cash-flow adjusted externally; do not pretend transfer is trading loss.
                s.update(cash=str(total*w[k]),peak=str(total*w[k]),dd="0",last_ts=ts)
            result={"status":"applied","action":"rebalance","total":str(total)}
            st["events"][event_id]={"payload":payload,"result":result}
            self._save(st);self.state=st
            return result.copy()
