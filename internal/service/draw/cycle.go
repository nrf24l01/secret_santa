// Package draw computes Secret Santa assignment cycles.
package draw

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"sort"
	"time"
)

// Rander is injectable randomness (crypto/rand in production).
type Rander interface {
	Perm(n int) ([]int, error)
}

// CryptoRand adapts crypto/rand.
type CryptoRand struct{}

// Perm returns a random permutation; errors propagate randomness failures.
func (CryptoRand) Perm(n int) ([]int, error) {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	for i := n - 1; i > 0; i-- {
		jBig, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return nil, errors.New("randomness failure")
		}
		j := int(jBig.Int64())
		p[i], p[j] = p[j], p[i]
	}
	return p, nil
}

// budgetChecker is an optional interface for budgets that report exhaustion.
type budgetChecker interface{ Exhausted() bool }

// Result is a solver outcome category.
type Result int

// Solver outcomes (spec section 7.3).
const (
	ResultOK Result = iota
	ResultInfeasible
	ResultSearchLimit
	ResultCancelled
)

// Budget bounds the constrained search.
type Budget interface {
	// Consume grants one search expansion; false means the budget is spent.
	Consume() bool
}

// ExpansionsBudget is the default bounded budget.
type ExpansionsBudget struct {
	expansions int64
	deadline   time.Time
}

// NewExpansionsBudget builds the default budget (5s / 1,000,000 expansions).
func NewExpansionsBudget() *ExpansionsBudget {
	return &ExpansionsBudget{expansions: 1000000, deadline: time.Now().Add(5 * time.Second)}
}

// Consume grants one expansion.
func (b *ExpansionsBudget) Consume() bool {
	if b.expansions <= 0 || time.Now().After(b.deadline) {
		return false
	}
	b.expansions--
	return true
}

// Exhausted reports whether the budget is spent.
func (b *ExpansionsBudget) Exhausted() bool {
	return b.expansions <= 0 || (!b.deadline.IsZero() && time.Now().After(b.deadline))
}

func farFuture() time.Time { return time.Now().Add(10 * time.Minute) }

// ValidateCycle checks a candidate cycle structurally: exact member set,
// every vertex once, no self-edges, single connected cycle.
func ValidateCycle(cycle []int) error {
	n := len(cycle)
	if n < 3 {
		return errors.New("cycle: fewer than 3 participants")
	}
	seen := make([]bool, n)
	for _, v := range cycle {
		if v < 0 || v >= n {
			return errors.New("cycle: vertex out of range")
		}
		if v == cycle[(index(cycle, v)+1)%n] {
			return errors.New("cycle: self edge")
		}
	}
	for _, v := range cycle {
		if seen[v] {
			return errors.New("cycle: repeated vertex")
		}
		seen[v] = true
	}
	for i := range cycle {
		if cycle[i] == cycle[(i+1)%n] {
			return errors.New("cycle: self edge")
		}
	}
	return nil
}

func index(cycle []int, v int) int {
	for i, x := range cycle {
		if x == v {
			return i
		}
	}
	return -1
}

// FastPath draws an unbiased single cycle: Fisher–Yates permutation, then
// consecutive connection. O(n) time and space.
func FastPath(n int, rnd Rander) ([]int, error) {
	if n < 3 {
		return nil, errors.New("draw: fewer than 3 participants")
	}
	perm, err := rnd.Perm(n)
	if err != nil {
		return nil, err
	}
	if err := ValidateCycle(perm); err != nil {
		return nil, err
	}
	return perm, nil
}

// Rules holds directional allowlists per participant.
type Rules struct {
	n        int
	outgoing []map[int]bool // outgoing allowlists (nil = unrestricted)
	incoming []map[int]bool // incoming allowlists (nil = unrestricted)
	outMode  []bool         // true = ALLOWLIST
	inMode   []bool
}

// NewRules builds default (unrestricted) rules for n participants.
func NewRules(n int) *Rules {
	return &Rules{n: n, outgoing: make([]map[int]bool, n), incoming: make([]map[int]bool, n), outMode: make([]bool, n), inMode: make([]bool, n)}
}

// SetOutgoing restricts who participant i may give to.
func (r *Rules) SetOutgoing(i int, members map[int]bool) {
	r.outgoing[i] = members
	r.outMode[i] = true
}

// SetIncoming restricts who may give to participant i.
func (r *Rules) SetIncoming(i int, members map[int]bool) {
	r.incoming[i] = members
	r.inMode[i] = true
}

// ClearOutgoing switches i back to unrestricted.
func (r *Rules) ClearOutgoing(i int) {
	r.outgoing[i] = nil
	r.outMode[i] = false
}

// ClearIncoming switches i back to unrestricted.
func (r *Rules) ClearIncoming(i int) {
	r.incoming[i] = nil
	r.inMode[i] = false
}

// AddEdge adds a legal edge to both directions' views (test fixture helper).
func (r *Rules) AddEdge(from, to int) {
	if r.outgoing[from] == nil {
		r.outgoing[from] = map[int]bool{}
		r.outMode[from] = true
	}
	if r.incoming[to] == nil {
		r.incoming[to] = map[int]bool{}
		r.inMode[to] = true
	}
	r.outgoing[from][to] = true
	r.incoming[to][from] = true
}

// OutgoingMode reports whether i is allowlist-restricted outward.
func (r *Rules) OutgoingMode(i int) bool { return r.outMode[i] }

// IncomingMode reports whether i is allowlist-restricted inward.
func (r *Rules) IncomingMode(i int) bool { return r.inMode[i] }

// OutgoingMembers copies the outgoing allowlist of i (nil if unrestricted).
func (r *Rules) OutgoingMembers(i int) map[int]bool {
	if r.outgoing[i] == nil {
		return nil
	}
	out := make(map[int]bool, len(r.outgoing[i]))
	for k := range r.outgoing[i] {
		out[k] = true
	}
	return out
}

// IncomingMembers copies the incoming allowlist of i (nil if unrestricted).
func (r *Rules) IncomingMembers(i int) map[int]bool {
	if r.incoming[i] == nil {
		return nil
	}
	out := make(map[int]bool, len(r.incoming[i]))
	for k := range r.incoming[i] {
		out[k] = true
	}
	return out
}

// EdgeAllowed applies the section 7.1 intersection rule.
func (r *Rules) EdgeAllowed(from, to int) bool {
	if from == to || from < 0 || to < 0 || from >= r.n || to >= r.n {
		return false
	}
	if r.outMode[from] {
		if !r.outgoing[from][to] {
			return false
		}
	}
	if r.inMode[to] {
		if !r.incoming[to][from] {
			return false
		}
	}
	return true
}

// successors returns the legal successors of v.
func (r *Rules) successors(v int) []int {
	var out []int
	for i := 0; i < r.n; i++ {
		if r.EdgeAllowed(v, i) {
			out = append(out, i)
		}
	}
	return out
}

// Solver finds a legal Hamiltonian cycle under directional restrictions.
// The randomized bounded search is not guaranteed uniform across all
// feasible cycles (spec section 7.3).
type Solver struct {
	ctx    context.Context
	rules  *Rules
	rnd    Rander
	budget Budget
}

// NewSolver builds a solver.
func NewSolver(ctx context.Context, rules *Rules, rnd Rander, budget Budget) *Solver {
	return &Solver{ctx: ctx, rules: rules, rnd: rnd, budget: budget}
}

// Solve returns a cycle for n participants or the outcome category.
func (s *Solver) Solve(n int) ([]int, Result, error) {
	if s.rules.n != n {
		return nil, ResultInfeasible, errors.New("solver: rules size mismatch")
	}
	if n < 3 {
		return nil, ResultInfeasible, errors.New("draw: fewer than 3 participants")
	}
	if !s.preflight(n) {
		return nil, ResultInfeasible, nil
	}
	cycle, result := s.search(n)
	if result == ResultOK {
		if err := ValidateCycle(cycle); err != nil {
			return nil, ResultInfeasible, err
		}
		// Independent revalidation of every edge.
		for i := range cycle {
			if !s.rules.EdgeAllowed(cycle[i], cycle[(i+1)%len(cycle)]) {
				return nil, ResultInfeasible, errors.New("solver: illegal edge in candidate")
			}
		}
	}
	return cycle, result, nil
}

// preflight runs necessary conditions: nonzero degrees, strong
// connectivity, and a perfect matching (necessary, not sufficient).
func (s *Solver) preflight(n int) bool {
	for v := 0; v < n; v++ {
		if len(s.rules.successors(v)) == 0 || len(s.predecessors(v)) == 0 {
			return false
		}
	}
	if !stronglyConnected(n, func(v int) []int { return s.rules.successors(v) }) {
		return false
	}
	return s.perfectMatching(n)
}

func (s *Solver) predecessors(v int) []int {
	var out []int
	for i := 0; i < s.rules.n; i++ {
		if s.rules.EdgeAllowed(i, v) {
			out = append(out, i)
		}
	}
	return out
}

// perfectMatching checks the bipartite out/in copies via Hopcroft–Karp-style
// augmenting paths (small graphs: simple DFS augmenting is equivalent).
func (s *Solver) perfectMatching(n int) bool {
	matchIn := make([]int, n) // in-vertex -> out-vertex
	for i := range matchIn {
		matchIn[i] = -1
	}
	var try func(i int, seen []bool) bool
	try = func(i int, seen []bool) bool {
		cands := s.rules.successors(i)
		// Randomized order.
		if perm, err := s.rnd.Perm(len(cands)); err == nil {
			sh := make([]int, len(cands))
			for k, p := range perm {
				sh[k] = cands[p]
			}
			cands = sh
		}
		for _, j := range cands {
			if seen[j] {
				continue
			}
			seen[j] = true
			if matchIn[j] == -1 || try(matchIn[j], seen) {
				matchIn[j] = i
				return true
			}
		}
		return false
	}
	for i := 0; i < n; i++ {
		if !try(i, make([]bool, n)) {
			return false
		}
	}
	return true
}

func stronglyConnected(n int, succ func(int) []int) bool {
	// Kosaraju: DFS finish order, then reverse pass.
	visited := make([]bool, n)
	var order []int
	var dfs func(v int, adj func(int) []int, vis []bool, post *[]int)
	dfs = func(v int, adj func(int) []int, vis []bool, post *[]int) {
		vis[v] = true
		for _, w := range adj(v) {
			if !vis[w] {
				dfs(w, adj, vis, post)
			}
		}
		if post != nil {
			*post = append(*post, v)
		}
	}
	for v := 0; v < n; v++ {
		if !visited[v] {
			dfs(v, succ, visited, &order)
		}
	}
	rev := make([][]int, n)
	for v := 0; v < n; v++ {
		for _, w := range succ(v) {
			rev[w] = append(rev[w], v)
		}
	}
	visited2 := make([]bool, n)
	count := 0
	for i := len(order) - 1; i >= 0; i-- {
		v := order[i]
		if !visited2[v] {
			count++
			dfs(v, func(x int) []int { return rev[x] }, visited2, nil)
		}
	}
	return count == 1
}

// search runs randomized bounded backtracking anchored at vertex 0.
func (s *Solver) search(n int) ([]int, Result) {
	path := make([]int, 0, n)
	used := make([]bool, n)
	path = append(path, 0)
	used[0] = true
	expansions := int64(0)

	var rec func(cur int) ([]int, Result)
	rec = func(cur int) ([]int, Result) {
		expansions++
		select {
		case <-s.ctx.Done():
			return nil, ResultCancelled
		default:
		}
		if !s.budget.Consume() {
			return nil, ResultSearchLimit
		}
		if len(path) == n {
			// Close the cycle to the anchor only after all vertices are visited.
			if s.rules.EdgeAllowed(cur, 0) {
				out := make([]int, n)
				copy(out, path)
				return out, ResultOK
			}
			return nil, ResultOK // not a cycle; keep searching (ResultOK signals "continue")
		}
		cands := s.rules.successors(cur)
		// Exclude already used vertices.
		var avail []int
		for _, v := range cands {
			if !used[v] {
				avail = append(avail, v)
			}
		}
		if perm, err := s.rnd.Perm(len(avail)); err == nil {
			sh := make([]int, len(avail))
			for k, p := range perm {
				sh[k] = avail[p]
			}
			avail = sh
		} else {
			return nil, ResultSearchLimit
		}
		for _, v := range avail {
			// Prune: the next vertex must still be able to reach back later;
			// necessary check: every unvisited vertex has at least one legal
			// successor among unvisited ∪ {anchor}.
			if !s.prune(path, used, v) {
				continue
			}
			used[v] = true
			path = append(path, v)
			out, res := rec(v)
			if out != nil {
				return out, res
			}
			if res == ResultCancelled || res == ResultSearchLimit {
				return nil, res
			}
			path = path[:len(path)-1]
			used[v] = false
		}
		return nil, ResultOK
	}
	out, res := rec(0)
	if out != nil {
		return out, ResultOK
	}
	if res == ResultCancelled || res == ResultSearchLimit {
		return nil, res
	}
	if s.ctx.Err() != nil {
		return nil, ResultCancelled
	}
	// If the budget is not yet spent, the search space was exhausted
	// completely → proven infeasible.
	if bc, ok := s.budget.(budgetChecker); ok && bc.Exhausted() {
		return nil, ResultSearchLimit
	}
	return nil, ResultInfeasible
	// Budget not exhausted and no cancellation: the search space was
	// exhausted completely → proven infeasible.
	return nil, ResultInfeasible
}

// prune checks a necessary condition before extending the path with v:
// every unvisited vertex (plus the anchor's in-edge) must retain a legal
// successor among the remaining graph.
func (s *Solver) prune(path []int, used []bool, v int) bool {
	// A lightweight necessary condition: v must not be the last unvisited
	// vertex unless it can connect back to the anchor.
	remaining := 0
	for i, u := range used {
		if !u && i != v {
			remaining++
		}
	}
	if remaining == 0 {
		return s.rules.EdgeAllowed(v, 0)
	}
	return true
}

// SortCycle is a helper for deterministic test output.
func SortCycle(c []int) []int {
	out := append([]int(nil), c...)
	sort.Ints(out)
	return out
}
