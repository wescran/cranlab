package content

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wescran/cranlab/internal/pds"
	"github.com/wescran/cranlab/internal/pds/pdstest"
	"modernc.org/sqlite/vtab"
)

var forbiddenPackages = []string{
	"github.com/wescran/cranlab/internal/pds",
	"database/sql",
	"modernc.org/sqlite",
}

func isForbiddenPackage(pkg string) bool {
	if pkg == "" {
		return false
	}
	for _, prefix := range forbiddenPackages {
		if pkg == prefix || strings.HasPrefix(pkg, prefix+"/") {
			return true
		}
	}
	return false
}

type boundaryLeak struct {
	Path    string
	Type    string
	Package string
}

func (l boundaryLeak) String() string {
	return fmt.Sprintf("%s: forbidden type %s (package %s)", l.Path, l.Type, l.Package)
}

func checkFuncResults(name string, fn reflect.Type) []boundaryLeak {
	if fn == nil || fn.Kind() != reflect.Func {
		panic(fmt.Sprintf("checkFuncResults: expected func type, got %v", fn))
	}
	var leaks []boundaryLeak
	visiting := make(map[reflect.Type]bool)
	for i := range fn.NumOut() {
		walkType(fn.Out(i), fmt.Sprintf("%s.result[%d]", name, i), visiting, &leaks)
	}
	return leaks
}

func checkReadInterface(iface reflect.Type) []boundaryLeak {
	if iface == nil || iface.Kind() != reflect.Interface {
		panic(fmt.Sprintf("checkReadInterface: expected interface type, got %v", iface))
	}
	root := iface.Name()
	if root == "" {
		root = "interface"
	}
	var leaks []boundaryLeak
	walkType(iface, root, make(map[reflect.Type]bool), &leaks)
	return leaks
}

func walkType(t reflect.Type, path string, visiting map[reflect.Type]bool, leaks *[]boundaryLeak) {
	if t == nil {
		return
	}
	if pkg := t.PkgPath(); isForbiddenPackage(pkg) {
		*leaks = append(*leaks, boundaryLeak{
			Path:    path,
			Type:    t.String(),
			Package: pkg,
		})
		return
	}
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)

	switch t.Kind() {
	case reflect.Pointer, reflect.Chan:
		walkType(t.Elem(), path, visiting, leaks)
	case reflect.Slice, reflect.Array:
		walkType(t.Elem(), path+"[]", visiting, leaks)
	case reflect.Map:
		walkType(t.Key(), path+"[key]", visiting, leaks)
		walkType(t.Elem(), path+"[value]", visiting, leaks)
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			walkType(f.Type, path+"."+f.Name, visiting, leaks)
		}
	case reflect.Func:
		walkFuncSignature(t, path, false, visiting, leaks)
	case reflect.Interface:
		for i := range t.NumMethod() {
			m := t.Method(i)
			walkFuncSignature(m.Type, path+"."+m.Name, false, visiting, leaks)
		}
	}

	walkConcreteMethods(t, path, visiting, leaks)
}

func walkFuncSignature(fn reflect.Type, path string, skipReceiver bool, visiting map[reflect.Type]bool, leaks *[]boundaryLeak) {
	start := 0
	if skipReceiver {
		start = 1
	}
	for i := start; i < fn.NumIn(); i++ {
		walkType(fn.In(i), fmt.Sprintf("%s.arg[%d]", path, i-start), visiting, leaks)
	}
	for i := range fn.NumOut() {
		walkType(fn.Out(i), fmt.Sprintf("%s.result[%d]", path, i), visiting, leaks)
	}
}

func walkConcreteMethods(t reflect.Type, path string, visiting map[reflect.Type]bool, leaks *[]boundaryLeak) {
	if t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface {
		return
	}
	var walked map[string]bool
	if n := t.NumMethod(); n > 0 {
		walked = make(map[string]bool, n)
		for i := range n {
			m := t.Method(i)
			if !m.IsExported() {
				continue
			}
			walked[m.Name] = true
			walkFuncSignature(m.Type, path+"."+m.Name, true, visiting, leaks)
		}
	}
	ptr := reflect.PointerTo(t)
	for i := range ptr.NumMethod() {
		m := ptr.Method(i)
		if !m.IsExported() || walked[m.Name] {
			continue
		}
		walkFuncSignature(m.Type, path+"."+m.Name, true, visiting, leaks)
	}
}

func TestContentStoreReadBoundary(t *testing.T) {
	iface := reflect.TypeOf((*ContentStore)(nil)).Elem()
	if iface.NumMethod() == 0 {
		t.Fatal("ContentStore has no methods")
	}
	if leaks := checkReadInterface(iface); len(leaks) > 0 {
		for _, l := range leaks {
			t.Errorf("ContentStore leaks forbidden type: %s", l)
		}
	}
}

type (
	boundaryRecursiveA struct {
		Self      *boundaryRecursiveA
		Left      *boundaryRecursiveB
		Right     *boundaryRecursiveB
		Primary   boundarySharedLeak
		Secondary boundarySharedLeak
	}
	boundaryRecursiveB struct {
		Back *boundaryRecursiveA
		Rows *sql.Rows
	}
	boundarySharedLeak struct {
		Raw *pds.Embed
	}
	readHandle[T any] struct {
		key string
	}
	boundaryMethodProjection struct {
		ID string
	}
)

func (h readHandle[T]) Read() T {
	var zero T
	return zero
}

func (p boundaryMethodProjection) Self() *boundaryMethodProjection { return &p }
func (p *boundaryMethodProjection) Load(*sql.Rows) error           { return nil }
func (p *boundaryMethodProjection) Raw() *pds.Post                 { return nil }

func TestReadBoundaryChecker(t *testing.T) {
	t.Run("nested PDS leak", func(t *testing.T) {
		type leakyNote struct {
			Embed *struct {
				Raw *pds.Embed
			}
			TestServer *pdstest.Server
		}
		type leakyStore interface {
			Notes() ([]leakyNote, error)
		}

		got := checkReadInterface(reflect.TypeOf((*leakyStore)(nil)).Elem())
		want := []boundaryLeak{
			{
				Path:    "leakyStore.Notes.result[0][].Embed.Raw",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "leakyStore.Notes.result[0][].TestServer",
				Type:    "pdstest.Server",
				Package: "github.com/wescran/cranlab/internal/pds/pdstest",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leaks = %+v, want %+v", got, want)
		}
	})

	t.Run("nested SQL and SQLite leaks", func(t *testing.T) {
		type sqlPayload struct {
			Rows    *sql.Rows
			Title   sql.NullString
			RawVal  driver.Value
			VTabCtx *vtab.Context
		}
		type leakySQLStore interface {
			Articles() ([]sqlPayload, error)
		}

		got := checkReadInterface(reflect.TypeOf((*leakySQLStore)(nil)).Elem())
		want := []boundaryLeak{
			{
				Path:    "leakySQLStore.Articles.result[0][].Rows",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "leakySQLStore.Articles.result[0][].Title",
				Type:    "sql.NullString",
				Package: "database/sql",
			},
			{
				Path:    "leakySQLStore.Articles.result[0][].RawVal",
				Type:    "driver.Value",
				Package: "database/sql/driver",
			},
			{
				Path:    "leakySQLStore.Articles.result[0][].VTabCtx",
				Type:    "vtab.Context",
				Package: "modernc.org/sqlite/vtab",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leaks = %+v, want %+v", got, want)
		}
	})

	t.Run("unexported, array, map, chan, func, and interface traversal", func(t *testing.T) {
		type leakyCursor interface {
			Next(pds.Post) (driver.Value, error)
		}
		type compositePayload struct {
			raw    *pds.Post
			Fixed  [2]pds.Facet
			Index  map[pds.StrongRef]sql.NullInt64
			Stream <-chan pds.Embed
			Decode func(pds.Document) (*sql.Rows, error)
			Cursor leakyCursor
		}
		type compositeStore interface {
			Fetch() (compositePayload, error)
		}

		got := checkReadInterface(reflect.TypeOf((*compositeStore)(nil)).Elem())
		want := []boundaryLeak{
			{
				Path:    "compositeStore.Fetch.result[0].raw",
				Type:    "pds.Post",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Fixed[]",
				Type:    "pds.Facet",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Index[key]",
				Type:    "pds.StrongRef",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Index[value]",
				Type:    "sql.NullInt64",
				Package: "database/sql",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Stream",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Decode.arg[0]",
				Type:    "pds.Document",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Decode.result[0]",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Cursor.Next.arg[0]",
				Type:    "pds.Post",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "compositeStore.Fetch.result[0].Cursor.Next.result[0]",
				Type:    "driver.Value",
				Package: "database/sql/driver",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leaks =\n%v\nwant =\n%v", got, want)
		}
	})

	t.Run("concrete type exported methods", func(t *testing.T) {
		type noteWithMethods struct {
			Cursor        readHandle[*sql.Rows]
			Projection    boundaryMethodProjection
			PtrProjection *boundaryMethodProjection
		}
		type methodLeakyStore interface {
			Notes() ([]noteWithMethods, error)
		}

		got := checkReadInterface(reflect.TypeOf((*methodLeakyStore)(nil)).Elem())
		want := []boundaryLeak{
			{
				Path:    "methodLeakyStore.Notes.result[0][].Cursor.Read.result[0]",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "methodLeakyStore.Notes.result[0][].Projection.Load.arg[0]",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "methodLeakyStore.Notes.result[0][].Projection.Raw.result[0]",
				Type:    "pds.Post",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "methodLeakyStore.Notes.result[0][].PtrProjection.Load.arg[0]",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "methodLeakyStore.Notes.result[0][].PtrProjection.Raw.result[0]",
				Type:    "pds.Post",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leaks =\n%v\nwant =\n%v", got, want)
		}

		type cleanHandleStore interface {
			Cursor() (readHandle[string], error)
		}
		if leaks := checkReadInterface(reflect.TypeOf((*cleanHandleStore)(nil)).Elem()); len(leaks) > 0 {
			t.Fatalf("clean generic handle reported unexpected leaks: %v", leaks)
		}
	})

	t.Run("read interface method parameters are checked", func(t *testing.T) {
		type leakyParamStore interface {
			FindNote(context.Context, sql.NullString) (Note, bool, error)
			Project(*pds.Embed) (*NoteEmbed, error)
		}

		got := checkReadInterface(reflect.TypeOf((*leakyParamStore)(nil)).Elem())
		want := []boundaryLeak{
			{
				Path:    "leakyParamStore.FindNote.arg[1]",
				Type:    "sql.NullString",
				Package: "database/sql",
			},
			{
				Path:    "leakyParamStore.Project.arg[0]",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leaks =\n%v\nwant =\n%v", got, want)
		}
	})

	t.Run("recursive types terminate and preserve distinct paths", func(t *testing.T) {
		type cleanNode struct {
			Label    string
			When     *time.Time
			Parent   *cleanNode
			Children []*cleanNode
		}
		type cleanRecursiveStore interface {
			Tree() (*cleanNode, error)
		}
		if leaks := checkReadInterface(reflect.TypeOf((*cleanRecursiveStore)(nil)).Elem()); len(leaks) > 0 {
			t.Fatalf("clean recursive store reported unexpected leaks: %v", leaks)
		}

		type (
			selfIface interface {
				Next() (selfIface, *pds.Post)
			}
			leakyRecursiveStore interface {
				Graph() (*boundaryRecursiveA, selfIface)
			}
		)

		got := checkReadInterface(reflect.TypeOf((*leakyRecursiveStore)(nil)).Elem())
		want := []boundaryLeak{
			{
				Path:    "leakyRecursiveStore.Graph.result[0].Left.Rows",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "leakyRecursiveStore.Graph.result[0].Right.Rows",
				Type:    "sql.Rows",
				Package: "database/sql",
			},
			{
				Path:    "leakyRecursiveStore.Graph.result[0].Primary.Raw",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "leakyRecursiveStore.Graph.result[0].Secondary.Raw",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "leakyRecursiveStore.Graph.result[1].Next.result[1]",
				Type:    "pds.Post",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leaks =\n%v\nwant =\n%v", got, want)
		}
	})

	t.Run("adapter function inputs are allowed while results are guarded", func(t *testing.T) {
		adapters := []struct {
			name string
			fn   any
		}{
			{"Articles", Articles},
			{"IsNote", IsNote},
			{"ProjectFacets", ProjectFacets},
			{"ProjectEmbed", ProjectEmbed},
		}
		for _, tc := range adapters {
			if leaks := checkFuncResults(tc.name, reflect.TypeOf(tc.fn)); len(leaks) > 0 {
				t.Errorf("%s reported unexpected leaks: %v", tc.name, leaks)
			}
		}

		// Synthetic adapter proves checkFuncResults ignores forbidden PDS/SQL inputs
		// when return values stay clean, without coupling CI to production adapter inputs.
		syntheticAdapter := func(*pds.Embed, sql.NullString) (*NoteEmbed, error) { return nil, nil }
		st := reflect.TypeOf(syntheticAdapter)
		var inputLeaks []boundaryLeak
		visiting := make(map[reflect.Type]bool)
		for i := range st.NumIn() {
			walkType(st.In(i), fmt.Sprintf("syntheticAdapter.arg[%d]", i), visiting, &inputLeaks)
		}
		wantInputLeaks := []boundaryLeak{
			{
				Path:    "syntheticAdapter.arg[0]",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
			{
				Path:    "syntheticAdapter.arg[1]",
				Type:    "sql.NullString",
				Package: "database/sql",
			},
		}
		if !reflect.DeepEqual(inputLeaks, wantInputLeaks) {
			t.Fatalf("syntheticAdapter input leaks = %+v, want %+v", inputLeaks, wantInputLeaks)
		}
		if leaks := checkFuncResults("syntheticAdapter", st); len(leaks) > 0 {
			t.Errorf("syntheticAdapter reported unexpected leaks: %v", leaks)
		}

		// Control: an adapter that leaks a PDS type in its return value must fail.
		type leakyResult struct {
			Raw *pds.Embed
		}
		leakyAdapter := func(in *pds.Embed) leakyResult { return leakyResult{Raw: in} }
		got := checkFuncResults("leakyAdapter", reflect.TypeOf(leakyAdapter))
		want := []boundaryLeak{
			{
				Path:    "leakyAdapter.result[0].Raw",
				Type:    "pds.Embed",
				Package: "github.com/wescran/cranlab/internal/pds",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("leakyAdapter leaks = %+v, want %+v", got, want)
		}
	})

	t.Run("exact and subpackage matching", func(t *testing.T) {
		cases := []struct {
			pkg  string
			want bool
		}{
			{"", false},
			{"time", false},
			{"github.com/wescran/cranlab/internal/content", false},
			{"github.com/wescran/cranlab/internal/pds", true},
			{"github.com/wescran/cranlab/internal/pds/pdstest", true},
			{"github.com/wescran/cranlab/internal/pds2", false},
			{"example.com/github.com/wescran/cranlab/internal/pds", false},
			{"database/sql", true},
			{"database/sql/driver", true},
			{"database/sqlite", false},
			{"database/sqlx", false},
			{"modernc.org/sqlite", true},
			{"modernc.org/sqlite/vtab", true},
			{"modernc.org/sqlite3", false},
		}
		for _, tc := range cases {
			if got := isForbiddenPackage(tc.pkg); got != tc.want {
				t.Errorf("isForbiddenPackage(%q) = %v, want %v", tc.pkg, got, tc.want)
			}
		}
	})
}
