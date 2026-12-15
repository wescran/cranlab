package content

import (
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
	for i := range iface.NumMethod() {
		m := iface.Method(i)
		leaks = append(leaks, checkFuncResults(root+"."+m.Name, m.Type)...)
	}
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
		for i := range t.NumIn() {
			walkType(t.In(i), fmt.Sprintf("%s.arg[%d]", path, i), visiting, leaks)
		}
		for i := range t.NumOut() {
			walkType(t.Out(i), fmt.Sprintf("%s.result[%d]", path, i), visiting, leaks)
		}
	case reflect.Interface:
		for i := range t.NumMethod() {
			m := t.Method(i)
			mPath := path + "." + m.Name
			for j := range m.Type.NumIn() {
				walkType(m.Type.In(j), fmt.Sprintf("%s.arg[%d]", mPath, j), visiting, leaks)
			}
			for j := range m.Type.NumOut() {
				walkType(m.Type.Out(j), fmt.Sprintf("%s.result[%d]", mPath, j), visiting, leaks)
			}
		}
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
)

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

	t.Run("legitimate PDS adapter inputs are allowed", func(t *testing.T) {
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
			ft := reflect.TypeOf(tc.fn)
			var inputLeaks []boundaryLeak
			visiting := make(map[reflect.Type]bool)
			for i := range ft.NumIn() {
				walkType(ft.In(i), fmt.Sprintf("%s.arg[%d]", tc.name, i), visiting, &inputLeaks)
			}
			if len(inputLeaks) == 0 {
				t.Errorf("%s expected to have a PDS input parameter for this test to be meaningful", tc.name)
			}
			if leaks := checkFuncResults(tc.name, ft); len(leaks) > 0 {
				t.Errorf("%s reported unexpected leaks: %v", tc.name, leaks)
			}
		}

		// Top-level read interface inputs are also allowed while outputs stay guarded.
		type adapterIface interface {
			Project(*pds.Embed) (*NoteEmbed, error)
		}
		if leaks := checkReadInterface(reflect.TypeOf((*adapterIface)(nil)).Elem()); len(leaks) > 0 {
			t.Errorf("adapterIface reported unexpected leaks: %v", leaks)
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
