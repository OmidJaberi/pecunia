package exchangegraph

import (
	"errors"
	"sort"

	"github.com/OmidJaberi/pecunia/internal/domain"
	"github.com/shopspring/decimal"
)

// edge means: 1 source unit = num/den target units.
type edge struct{ num, den decimal.Decimal }

type CurrencyGraph struct {
	edges map[string]map[string]edge
}

func NewCurrencyGraph(rates []domain.ExchangeRate) *CurrencyGraph {
	g := &CurrencyGraph{edges: map[string]map[string]edge{}}
	add := func(from, to string, e edge) {
		if g.edges[from] == nil {
			g.edges[from] = map[string]edge{}
		}
		g.edges[from][to] = e
	}
	one := decimal.NewFromInt(1)
	for _, r := range rates {
		if r.Rate.IsZero() {
			continue
		}
		add(r.From, r.To, edge{r.Rate, one})
		add(r.To, r.From, edge{one, r.Rate})
	}
	return g
}

// Convert follows the shortest chain of rates from one unit to another.
func (g *CurrencyGraph) Convert(amount decimal.Decimal, from, to string) (decimal.Decimal, error) {
	type step struct {
		unit string
		e    edge
	}
	one := decimal.NewFromInt(1)
	queue := []step{{from, edge{one, one}}}
	seen := map[string]bool{from: true}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		if v.unit == to {
			return amount.Mul(v.e.num).Div(v.e.den), nil
		}
		next := make([]string, 0, len(g.edges[v.unit]))
		for u := range g.edges[v.unit] {
			next = append(next, u)
		}
		sort.Strings(next)
		for _, u := range next {
			if !seen[u] {
				seen[u] = true
				e := g.edges[v.unit][u]
				queue = append(queue, step{u, edge{v.e.num.Mul(e.num), v.e.den.Mul(e.den)}})
			}
		}
	}
	return decimal.Zero, errors.New("no rate connects " + from + " to " + to)
}
