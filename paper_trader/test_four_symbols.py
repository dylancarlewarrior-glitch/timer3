import tempfile, unittest
from pathlib import Path
from decimal import Decimal as D
from four_symbols import PaperBook, CONFIG
class PaperTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.path=Path(self.tmp.name)/"state.json"
        self.b=PaperBook(self.path)
    def tearDown(self):self.tmp.cleanup()
    def p(self,i,k,t,a,px=100,side=0,rate=0):
        return self.b.process(i,k,CONFIG[k][0],t,a,px,side,rate)
    def test_isolation(self):
        a=self.p("a","DoubleRetest",1,"open",side=1)
        self.p("b","Shadow",1,"open",side=-1)
        self.p("c","TrendHunter",1,"open",side=1)
        self.p("d","WilliamsShort",1,"open",side=-1)
        before=self.b.state["sleeves"]["TrendHunter"].copy()
        shadow=self.b.state["sleeves"]["Shadow"].copy()
        self.p("e","DoubleRetest",2,"close",110,1)
        self.assertEqual(self.b.state["sleeves"]["Shadow"],shadow)
        self.assertEqual(self.b.state["sleeves"]["TrendHunter"],before)
        self.assertEqual(self.b.state["sleeves"]["WilliamsShort"]["side"],-1)
    def test_idempotent_restart(self):
        a=self.p("a","DoubleRetest",1,"open",side=1)
        self.b=PaperBook(self.path)
        self.assertEqual(a,self.p("a","DoubleRetest",1,"open",side=1))
        self.assertEqual(self.b.state["sleeves"]["DoubleRetest"]["opens"],1)
        with self.assertRaises(ValueError):self.p("a","DoubleRetest",1,"open",101,1)
    def test_duplicate_and_reverse(self):
        self.p("a","Shadow",1,"open",side=1)
        self.assertEqual(self.p("b","Shadow",2,"open",side=-1)["status"],"rejected")
        with self.assertRaises(ValueError):self.p("c","Shadow",3,"close",side=-1)
        self.p("d","Shadow",3,"close",side=1)
        self.assertEqual(self.p("e","Shadow",3,"open",side=-1)["status"],"rejected")
        self.assertEqual(self.p("f","Shadow",4,"open",side=-1)["status"],"applied")
    def test_funding(self):
        self.p("a","DoubleRetest",1,"funding",rate=".001")
        self.p("b","DoubleRetest",1,"open",side=1)
        s=self.b.state["sleeves"]["DoubleRetest"]
        self.assertEqual(s["side"],1)
        cash=D(s["cash"]);qty=D(s["qty"])
        self.p("c","DoubleRetest",2,"funding",rate=".001")
        self.assertEqual(D(self.b.state["sleeves"]["DoubleRetest"]["cash"]),cash-qty*D(".1"))
        self.assertEqual(self.p("d","DoubleRetest",2,"funding",rate=".001")["status"],"rejected")
    def test_cost(self):
        a=self.p("a","DoubleRetest",1,"open",side=1)
        b=self.p("b","DoubleRetest",2,"close",110,1)
        q=D(a["qty"]);e=D(a["fill"]);x=D(b["fill"])
        self.assertEqual(D(b["pnl"]),-q*e*D(".0005")+q*(x-e)-q*x*D(".0005"))
    def test_liquidation(self):
        self.p("a","Shadow",1,"open",side=1)
        self.assertEqual(self.p("b","Shadow",2,"mark",50)["status"],"liquidated")
        self.assertEqual(self.p("c","Shadow",3,"open",side=1)["status"],"rejected")
        self.assertEqual(self.b.state["sleeves"]["DoubleRetest"]["cash"],"300")
    def test_rebalance(self):
        w={"DoubleRetest":".3","Shadow":".3","TrendHunter":".3","WilliamsShort":".1"}
        self.p("a","DoubleRetest",1,"open",side=1)
        with self.assertRaises(ValueError):self.b.rebalance("r",2,w)
        self.p("b","DoubleRetest",3,"close",110,1)
        total=sum(D(s["cash"]) for s in self.b.state["sleeves"].values())
        z=self.b.rebalance("r",4,w)
        self.assertEqual(D(z["total"]),total)
        self.assertEqual(sum(D(s["cash"]) for s in self.b.state["sleeves"].values()),total)
        self.assertEqual(self.b.rebalance("r",4,w),z)
    def test_invalid(self):
        with self.assertRaises(ValueError):self.b.process("a","DoubleRetest","MANTAUSDT",1,"open",100,1)
        with self.assertRaises(ValueError):self.p("b","WilliamsShort",1,"open",side=1)
        with self.assertRaises(ValueError):self.p("c","Shadow",1,"open",float("nan"),1)
        self.p("d","Shadow",2,"mark")
        with self.assertRaises(ValueError):self.p("e","Shadow",1,"open",side=1)
if __name__=="__main__": unittest.main(verbosity=2)
