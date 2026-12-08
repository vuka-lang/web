package main

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
)

// The admin scenario's users each load one page of an admin app, chosen by
// their number from the mix: a list page (most on the default view), a record's
// detail, or their profile form.

type weighted struct {
	names []string
	cum   []float64
}

func parseWeights(s string) (weighted, error) {
	var w weighted
	var sum float64
	for _, part := range strings.Split(s, ",") {
		name, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		f, err := strconv.ParseFloat(val, 64)
		if !ok || err != nil || f < 0 {
			return w, fmt.Errorf("weights %q: want name=fraction,…", s)
		}
		sum += f
		w.names, w.cum = append(w.names, name), append(w.cum, sum)
	}
	if sum <= 0 {
		return w, fmt.Errorf("weights %q sum to nothing", s)
	}
	for i := range w.cum {
		w.cum[i] /= sum
	}
	return w, nil
}

func (w weighted) pick(rng *rand.Rand) string {
	x := rng.Float64()
	for i, c := range w.cum {
		if x < c {
			return w.names[i]
		}
	}
	return w.names[len(w.names)-1]
}

var (
	adminSorts = []string{"id", "-id", "customer", "amount", "-amount", "placed"}
	adminTerms = []string{"kili", "tanga", "paid", "mwa"}
)

// adminPage is the address user i loads.
func (r *runner) adminPage(i int) string {
	o := r.o
	u := i
	if o.users > 0 {
		u = i % o.users
	}
	role := r.roles.pick(rand.New(rand.NewPCG(9, uint64(u))))
	rng := rand.New(rand.NewPCG(7, uint64(i)))
	q := url.Values{"u": {strconv.Itoa(u + 1)}, "role": {role}}
	switch r.pages.pick(rng) {
	case "order":
		q.Set("id", strconv.Itoa(1+rng.IntN(max(1, o.records))))
		return "/order?" + q.Encode()
	case "profile":
		return "/profile?" + q.Encode()
	}
	if rng.Float64() >= o.popular {
		q.Set("page", strconv.Itoa(1+rng.IntN(max(1, o.listPages))))
		q.Set("sort", adminSorts[rng.IntN(len(adminSorts))])
		if rng.IntN(3) == 0 {
			q.Set("q", adminTerms[rng.IntN(len(adminTerms))])
		}
	}
	return "/orders?" + q.Encode()
}
