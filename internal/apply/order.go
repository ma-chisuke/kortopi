package apply

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ma-chisuke/kortopi/internal/declaration"
)

// Order is the order in which an apply writes the tables of a run, and what
// it defers. A script of the plan writes in the same order (ADR-0020).
type Order struct {
	// Tables are the tables in the order in which their rows are inserted
	// and updated, so that a referenced table comes before the tables that
	// reference it. Deletions run in the reverse order.
	Tables []declaration.TableName
	// Deferred are the foreign keys to defer to the commit, sorted by the
	// referencing table and then by name, one for each constraint.
	Deferred []ForeignKey
	// Cycles are the cycles that no order can serve: an apply refuses them.
	Cycles []Cycle
}

// Cycle is a cycle of foreign keys that the database enforces and that are
// not deferrable, two or more of whose tables have rows to write. Their
// statements can depend on each other in both directions, so no order of
// them can be right for every row.
type Cycle struct {
	// Tables are the tables of the cycle, sorted.
	Tables []declaration.TableName
	// Keys are the foreign keys of the cycle, sorted by the referencing
	// table and then by name. One constraint can hold several of them,
	// between the partitions of the tables that it links.
	Keys []ForeignKey
	// Writing are the tables of the cycle that have rows to write.
	Writing []declaration.TableName
}

// Error says what the cycle is and what to change. The rows of the tables
// can need each other in turn, which no order serves: whether they do is not
// checked, so the cycle is refused for all of them.
func (c Cycle) Error() string {
	names := c.KeyNames()
	keys, these := "foreign keys that are not deferrable", "one of these foreign keys"
	if len(names) == 1 {
		keys, these = "a foreign key that is not deferrable", "this foreign key"
	}
	return fmt.Sprintf("tables %s reference each other through %s, %s, and tables %s have rows to write, "+
		"so their rows can need each other in turn, which no order of these tables can serve: declare %s DEFERRABLE",
		joinAnd(tableNames(c.Tables)), keys, joinAnd(names), joinAnd(tableNames(c.Writing)), these)
}

// KeyNames returns each constraint of the cycle once, as its quoted name and
// the table that defines it, such as "a_b" of a.a, and, for a constraint
// that declared partitions hold through a partitioned table above them, or
// a declared partitioned table through a partition below it, those tables,
// each once, as in "p_b" of a.p (for the rows of a.p_1 and a.p_2).
func (c Cycle) KeyNames() []string {
	var first []ForeignKey
	var rowsOf [][]string
	for _, k := range c.Keys {
		i := slices.IndexFunc(first, func(f ForeignKey) bool { return sameConstraint(f, k) })
		if i < 0 {
			first, rowsOf = append(first, k), append(rowsOf, nil)
			i = len(first) - 1
		}
		if k.RowsOf() != "" && !slices.Contains(rowsOf[i], k.Table.String()) {
			rowsOf[i] = append(rowsOf[i], k.Table.String())
		}
	}
	names := make([]string, len(first))
	for i, k := range first {
		names[i] = strconv.Quote(k.Name) + " of " + k.Constraint().String()
		if len(rowsOf[i]) > 0 {
			names[i] += " (for the rows of " + joinAnd(rowsOf[i]) + ")"
		}
	}
	return names
}

// tableNames returns the names of tables as strings.
func tableNames(tables []declaration.TableName) []string {
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = t.String()
	}
	return names
}

// Arrange returns the order in which an apply writes the tables of a run
// (ADR-0017, ADR-0026). A referenced table comes before the tables that
// reference it; ties are broken by schema and then by name, so the order is
// the same on every run.
//
// It also returns the foreign keys to defer to the commit: the deferrable
// keys of a cycle of two or more tables in which two or more tables have
// rows to write. In any cycle, a deferrable key does not order the tables.
// Nothing else is deferred: PostgreSQL checks a key that is not deferred at
// the end of each statement, which is all that the statements of one table
// need, also for a key from a table to itself. And SET CONSTRAINTS acts on
// every constraint of that name in the schema, so a deferral that is not
// needed could fail for an unrelated table.
//
// writes holds the tables that have rows to write. A cycle that is left when
// the deferrable keys are set aside is returned in Cycles when two or more
// of its tables have rows to write; its tables are then placed by name. When
// only one table of such a cycle writes, the others do not change, so any
// order works, and a reference that its rows break is the ordinary error of
// the database.
//
// Keys that name a table outside tables do not affect the order, and
// neither do keys that the database does not enforce (ForeignKey.NotEnforced,
// ADR-0049): the database checks nothing for such a key, so any order of its
// tables writes their rows, and it needs no deferral and closes no cycle.
func Arrange(tables []declaration.TableName, keys []ForeignKey, writes map[declaration.TableName]bool) Order {
	names := slices.Clone(tables)
	slices.SortFunc(names, compareNames)
	names = slices.Compact(names)
	keys = slices.DeleteFunc(slices.Clone(keys), func(k ForeignKey) bool { return k.NotEnforced })
	slices.SortStableFunc(keys, func(a, b ForeignKey) int {
		return cmp.Or(compareNames(a.Table, b.Table), cmp.Compare(a.Name, b.Name), compareNames(a.References, b.References),
			compareNames(a.Constraint(), b.Constraint()))
	})
	index := make(map[declaration.TableName]int, len(names))
	for i, n := range names {
		index[n] = i
	}

	// An edge runs from the referenced table to the referencing one. A key
	// from a table to itself is no edge: PostgreSQL checks it at the end of
	// each statement, so one statement needs nothing special.
	var edges []edge
	for i, k := range keys {
		from, okFrom := index[k.References]
		to, okTo := index[k.Table]
		if okFrom && okTo && from != to {
			edges = append(edges, edge{from: from, to: to, key: i})
		}
	}

	g := graph{nodes: len(names), edges: edges}
	cycles := g.components()
	// writers counts the tables of a component that have rows to write.
	writers := func(component []int) int {
		count := 0
		for _, n := range component {
			if writes[names[n]] {
				count++
			}
		}
		return count
	}

	deferKey := make([]bool, len(keys))
	// In a cycle, a deferrable key is deferred and does not order the
	// tables; the other keys still do.
	var kept []edge
	for _, e := range edges {
		c := cycles.of[e.from]
		if c != cycles.of[e.to] || !keys[e.key].Deferrable {
			kept = append(kept, e)
			continue
		}
		if writers(cycles.members[c]) > 1 {
			deferKey[e.key] = true
		}
	}

	g = graph{nodes: len(names), edges: kept}
	left := g.components()
	var o Order
	for c, members := range left.members {
		if writers(members) > 1 {
			o.Cycles = append(o.Cycles, cycleOf(names, keys, kept, left.of, c, writes))
		}
	}
	for i, k := range keys {
		// A constraint that holds several keys, between partitions of the
		// tables that it links, is deferred once, with all of them.
		if deferKey[i] && !slices.ContainsFunc(o.Deferred, func(d ForeignKey) bool { return sameConstraint(d, k) }) {
			o.Deferred = append(o.Deferred, k)
		}
	}
	o.Tables = make([]declaration.TableName, 0, len(names))
	for _, c := range g.sortComponents(left) {
		for _, n := range left.members[c] {
			o.Tables = append(o.Tables, names[n])
		}
	}
	slices.SortFunc(o.Cycles, func(a, b Cycle) int { return compareNames(a.Tables[0], b.Tables[0]) })
	return o
}

// order returns the order of Arrange for an apply, which refuses every
// cycle that Arrange finds.
func order(tables []declaration.TableName, keys []ForeignKey, writes map[declaration.TableName]bool) ([]declaration.TableName, []ForeignKey, error) {
	o := Arrange(tables, keys, writes)
	if len(o.Cycles) > 0 {
		errs := make([]error, len(o.Cycles))
		for i, c := range o.Cycles {
			errs[i] = c
		}
		return nil, nil, errors.Join(errs...)
	}
	return o.Tables, o.Deferred, nil
}

// cycleOf returns the cycle of component c, whose keys are all not
// deferrable.
func cycleOf(names []declaration.TableName, keys []ForeignKey, edges []edge, of []int, c int, writes map[declaration.TableName]bool) Cycle {
	var cycle Cycle
	for n, comp := range of {
		if comp == c {
			cycle.Tables = append(cycle.Tables, names[n])
			if writes[names[n]] {
				cycle.Writing = append(cycle.Writing, names[n])
			}
		}
	}
	var inCycle []int
	for _, e := range edges {
		if of[e.from] == c && of[e.to] == c {
			inCycle = append(inCycle, e.key)
		}
	}
	slices.Sort(inCycle)
	for _, i := range inCycle {
		cycle.Keys = append(cycle.Keys, keys[i])
	}
	return cycle
}

// joinAnd joins items as a list in a sentence: "a", "a and b", "a, b, and c".
func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// compareNames orders table names by schema and then by name.
func compareNames(a, b declaration.TableName) int {
	return cmp.Or(cmp.Compare(a.Schema, b.Schema), cmp.Compare(a.Name, b.Name))
}

// edge is a foreign key between two tables: from the referenced table to the
// referencing one, by their indexes. key is the index of the foreign key.
type edge struct {
	from, to int
	key      int
}

// graph is a directed graph of nodes 0 to nodes-1.
type graph struct {
	nodes int
	edges []edge
}

// components are the strongly connected components of a graph: of holds
// the component of each node, and members the nodes of each component, in
// ascending order. A component of more than one node holds a cycle.
type components struct {
	of      []int
	members [][]int
}

// components finds the strongly connected components with the algorithm of
// Tarjan.
func (g graph) components() components {
	next := make([][]int, g.nodes)
	for _, e := range g.edges {
		next[e.from] = append(next[e.from], e.to)
	}
	const unvisited = -1
	t := tarjan{
		next:    next,
		index:   make([]int, g.nodes),
		low:     make([]int, g.nodes),
		onStack: make([]bool, g.nodes),
		result:  components{of: make([]int, g.nodes)},
	}
	for n := range g.nodes {
		t.index[n] = unvisited
	}
	for n := range g.nodes {
		if t.index[n] == unvisited {
			t.visit(n)
		}
	}
	return t.result
}

// tarjan is the state of one search for strongly connected components.
type tarjan struct {
	next    [][]int
	index   []int
	low     []int
	onStack []bool
	stack   []int
	counter int
	result  components
}

func (t *tarjan) visit(n int) {
	t.index[n] = t.counter
	t.low[n] = t.counter
	t.counter++
	t.stack = append(t.stack, n)
	t.onStack[n] = true
	for _, m := range t.next[n] {
		switch {
		case t.index[m] == -1:
			t.visit(m)
			t.low[n] = min(t.low[n], t.low[m])
		case t.onStack[m]:
			t.low[n] = min(t.low[n], t.index[m])
		}
	}
	if t.low[n] != t.index[n] {
		return
	}
	c := len(t.result.members)
	var members []int
	for {
		m := t.stack[len(t.stack)-1]
		t.stack = t.stack[:len(t.stack)-1]
		t.onStack[m] = false
		t.result.of[m] = c
		members = append(members, m)
		if m == n {
			break
		}
	}
	slices.Sort(members)
	t.result.members = append(t.result.members, members)
}

// sortComponents returns the components of g in an order in which every
// edge between two components runs forward. Among the components that are
// ready, the one with the lowest node comes first.
func (g graph) sortComponents(c components) []int {
	count := len(c.members)
	waiting := make([]int, count)
	next := make([][]int, count)
	for _, e := range g.edges {
		from, to := c.of[e.from], c.of[e.to]
		if from != to {
			next[from] = append(next[from], to)
			waiting[to]++
		}
	}
	done := make([]bool, count)
	sorted := make([]int, 0, count)
	for len(sorted) < count {
		pick := -1
		for comp := range count {
			if !done[comp] && waiting[comp] == 0 && (pick == -1 || c.members[comp][0] < c.members[pick][0]) {
				pick = comp
			}
		}
		done[pick] = true
		sorted = append(sorted, pick)
		for _, to := range next[pick] {
			waiting[to]--
		}
	}
	return sorted
}
