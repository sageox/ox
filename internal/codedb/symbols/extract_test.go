package symbols

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtract_Go_FunctionWithCallRefs(t *testing.T) {
	t.Parallel()

	src := `package main

import "fmt"

func greet(name string) string {
	return fmt.Sprintf("hello %s", name)
}

func main() {
	msg := greet("world")
	fmt.Println(msg)
}
`
	syms, refs := Extract(src, "go")

	// should find greet and main functions
	symNames := map[string]bool{}
	for _, s := range syms {
		symNames[s.Name] = true
	}
	for _, want := range []string{"greet", "main"} {
		if !symNames[want] {
			t.Errorf("missing symbol %q in %v", want, symNames)
		}
	}

	// should find call references
	refNames := map[string]bool{}
	for _, r := range refs {
		refNames[r.RefName] = true
	}
	if !refNames["greet"] {
		t.Errorf("missing call ref to greet in %v", refNames)
	}

	// greet call should be contained in main function
	for _, r := range refs {
		if r.RefName == "greet" {
			if r.ContainingSymIdx < 0 {
				t.Error("greet call should have a containing symbol")
			} else if syms[r.ContainingSymIdx].Name != "main" {
				t.Errorf("greet call contained in %q, want main", syms[r.ContainingSymIdx].Name)
			}
		}
	}
}

func TestExtract_Go_TypeInfo(t *testing.T) {
	t.Parallel()

	src := `package main

func add(a int, b int) int {
	return a + b
}
`
	syms, _ := Extract(src, "go")
	var addSym *Symbol
	for i := range syms {
		if syms[i].Name == "add" {
			addSym = &syms[i]
			break
		}
	}
	if addSym == nil {
		t.Fatal("did not find add function")
	}
	if addSym.Params == "" {
		t.Error("expected non-empty Params for add function")
	}
	if addSym.Signature == "" {
		t.Error("expected non-empty Signature for add function")
	}
}

// TestExtract_Go_EveryDefinitionForm checks that each Go definition form is
// extracted exactly once, under its own name and kind.
// Failure prevented: a gotreesitter upgrade changes the bundled tags query and
// a definition form silently drops out of CodeDB (v0.59.0 dropped const and
// var), only some names of a multi-name declaration survive (v0.13.0 kept the
// last, v0.59.0 with a `name:` field the first), or a return type is recorded
// as a function (v0.13.0 did).
func TestExtract_Go_EveryDefinitionForm(t *testing.T) {
	t.Parallel()

	src := `package main

const Timeout = 60

const w, h = 512, 512

const (
	First = iota
	Second
)

var Registry = map[string]int{}

var alias = Registry

var (
	hits   int
	misses int
)

type Server struct{}

type Store interface {
	Get(key string) (string, error)
}

type ID = string

func Run() error { return nil }

func (s *Server) Serve() bool { return true }
`
	syms, _ := Extract(src, "go")
	got := map[string][]string{} // name -> one kind per extracted symbol
	for _, s := range syms {
		got[s.Name] = append(got[s.Name], s.Kind)
	}
	for _, want := range []struct{ name, kind string }{
		{"Timeout", "constant"},
		{"w", "constant"},
		{"h", "constant"},
		{"First", "constant"},
		{"Second", "constant"},
		{"Registry", "variable"},
		{"alias", "variable"},
		{"hits", "variable"},
		{"misses", "variable"},
		{"Server", "struct"},
		{"Store", "interface"},
		{"Get", "method"},
		{"ID", "type"},
		{"Run", "function"},
		{"Serve", "method"},
	} {
		if kinds := got[want.name]; len(kinds) != 1 || kinds[0] != want.kind {
			t.Errorf("%s: extracted as %v, want exactly [%s]", want.name, kinds, want.kind)
		}
	}
	for _, typ := range []string{"error", "bool", "string"} {
		if kinds, ok := got[typ]; ok {
			t.Errorf("type %q extracted as a definition %v", typ, kinds)
		}
	}
}

// TestExtract_Go_MultiNameDeclarationsAreSiblings checks that the names in one
// declaration share the declaration's parent.
// Failure prevented: each name in `const w, h = 1, 2` takes the whole spec's
// span, equal spans were read as nesting, and CodeDB stored `h` as a child of
// `w` and a function's local `b` as a child of `a`.
func TestExtract_Go_MultiNameDeclarationsAreSiblings(t *testing.T) {
	t.Parallel()

	src := `package main

const w, h = 512, 512

func size() {
	var a, b int
}
`
	syms, _ := Extract(src, "go")
	parent := map[string]string{} // name -> parent name, "" at top level
	for _, s := range syms {
		parent[s.Name] = ""
		if s.ParentIdx >= 0 {
			parent[s.Name] = syms[s.ParentIdx].Name
		}
	}
	for name, want := range map[string]string{"w": "", "h": "", "a": "size", "b": "size"} {
		got, ok := parent[name]
		if !ok {
			t.Errorf("%s: not extracted", name)
		} else if got != want {
			t.Errorf("%s: parent %q, want %q", name, got, want)
		}
	}
}

func TestExtract_Python(t *testing.T) {
	t.Parallel()

	src := `class Calculator:
    def add(self, a, b):
        return a + b

    def multiply(self, a, b):
        return a * b

def main():
    calc = Calculator()
    calc.add(1, 2)
`
	syms, refs := Extract(src, "python")
	if len(syms) == 0 {
		t.Fatal("expected symbols from Python source")
	}

	symNames := map[string]bool{}
	for _, s := range syms {
		symNames[s.Name] = true
	}
	for _, want := range []string{"Calculator", "add", "multiply", "main"} {
		if !symNames[want] {
			t.Errorf("missing Python symbol %q", want)
		}
	}

	// add and multiply should be nested under Calculator
	for _, s := range syms {
		if s.Name == "add" || s.Name == "multiply" {
			if s.ParentIdx < 0 {
				t.Errorf("%s should have a parent (Calculator)", s.Name)
			} else if syms[s.ParentIdx].Name != "Calculator" {
				t.Errorf("%s parent = %q, want Calculator", s.Name, syms[s.ParentIdx].Name)
			}
		}
	}

	if len(refs) == 0 {
		t.Error("expected at least one call ref from Python source")
	}
}

func TestExtract_TypeScript(t *testing.T) {
	t.Parallel()

	src := `interface Logger {
    log(message: string): void;
}

function createLogger(name: string): Logger {
    return { log: (msg) => console.log(msg) };
}

class App {
    private logger: Logger;
    constructor(name: string) {
        this.logger = createLogger(name);
    }
}
`
	syms, refs := Extract(src, "typescript")
	if len(syms) == 0 {
		t.Fatal("expected symbols from TypeScript source")
	}

	symNames := map[string]bool{}
	for _, s := range syms {
		symNames[s.Name] = true
	}
	for _, want := range []string{"Logger", "createLogger", "App"} {
		if !symNames[want] {
			t.Errorf("missing TypeScript symbol %q", want)
		}
	}

	// should have ref to createLogger
	refNames := map[string]bool{}
	for _, r := range refs {
		refNames[r.RefName] = true
	}
	if !refNames["createLogger"] {
		t.Errorf("missing call ref to createLogger")
	}
}

func TestExtract_Rust(t *testing.T) {
	t.Parallel()

	src := `struct Config {
    name: String,
}

fn create_config(name: &str) -> Config {
    Config { name: name.to_string() }
}

fn main() {
    let cfg = create_config("test");
}
`
	syms, refs := Extract(src, "rust")
	if len(syms) == 0 {
		t.Fatal("expected symbols from Rust source")
	}

	symNames := map[string]bool{}
	for _, s := range syms {
		symNames[s.Name] = true
	}
	for _, want := range []string{"Config", "create_config", "main"} {
		if !symNames[want] {
			t.Errorf("missing Rust symbol %q", want)
		}
	}

	refNames := map[string]bool{}
	for _, r := range refs {
		refNames[r.RefName] = true
	}
	if !refNames["create_config"] {
		t.Errorf("missing Rust call ref to create_config")
	}
}

func TestExtract_C(t *testing.T) {
	t.Parallel()

	src := `#include <stdio.h>

struct Point {
    int x;
    int y;
};

int add(int a, int b) {
    return a + b;
}

int main() {
    printf("%d\n", add(1, 2));
    return 0;
}
`
	syms, refs := Extract(src, "c")
	if len(syms) == 0 {
		t.Fatal("expected symbols from C source")
	}

	symNames := map[string]bool{}
	for _, s := range syms {
		symNames[s.Name] = true
	}
	if !symNames["add"] {
		t.Errorf("missing C symbol add")
	}
	if !symNames["main"] {
		t.Errorf("missing C symbol main")
	}

	refNames := map[string]bool{}
	for _, r := range refs {
		refNames[r.RefName] = true
	}
	if !refNames["add"] {
		t.Errorf("missing C call ref to add")
	}
}

func TestExtract_JavaScript(t *testing.T) {
	t.Parallel()

	src := `function fetchData(url) {
    return fetch(url).then(r => r.json());
}

class DataService {
    async getData() {
        return fetchData("/api/data");
    }
}
`
	syms, _ := Extract(src, "javascript")
	if len(syms) == 0 {
		t.Fatal("expected symbols from JavaScript source")
	}

	symNames := map[string]bool{}
	for _, s := range syms {
		symNames[s.Name] = true
	}
	if !symNames["fetchData"] {
		t.Errorf("missing JS symbol fetchData")
	}
	if !symNames["DataService"] {
		t.Errorf("missing JS symbol DataService")
	}
}

// TestExtract_DefinitionsAndCalls checks every definition and call Extract
// records for a realistic file in each language of its table, with parents and
// type info.
// Failure prevented: a definition or call form drops out of CodeDB, a pattern
// that matches any child records a receiver as a call (`orders.get(id)`
// recorded `orders`) or an endless method's body as a second method
// (`def total = subtotal` recorded `subtotal`), a signature runs past the
// header into the body, a JavaScript or TypeScript function bound to a name
// (`const List = () => <ul/>`, `exports.start = function () {}`,
// `{ save: () => {} }`, a class field `increment = () => {}`) is no symbol, so
// its calls count toward the enclosing function, or a TypeScript type alias or
// abstract class is no symbol.
func TestExtract_DefinitionsAndCalls(t *testing.T) {
	t.Parallel()
	type def struct{ Kind, Name, Parent, ReturnType, Params, Signature string }
	type call struct{ Name, In string }
	cases := []struct {
		lang  string
		src   string
		defs  []def
		calls []call
	}{
		{
			lang: "java",
			src: `package shop;

public class OrderService implements Auditable {
    private final Map<String, Order> orders = new HashMap<>();
    private final Map<String, Order> archive = new java.util.TreeMap<>();
    private final Locale locale = new Locale.Builder().build();

    public OrderService(Repository repo) {
        super(repo);
    }

    public static OrderService create(Repository repo) {
        return new OrderService(repo);
    }

    public Order find(String id) {
        Order o = orders.get(id);
        validate(o);
        return o;
    }

    public static <T> List<T> sorted(List<T> items) {
        return items.stream().sorted().toList();
    }
}

interface Auditable {
    String audit(Order order);
}

enum Status { OPEN, CLOSED }

record Point(int x, int y) {
    int sum() { return x + y; }
}
`,
			defs: []def{
				{"class", "OrderService", "", "", "", ""},
				{"constructor", "OrderService", "OrderService", "", "Repository repo", "public OrderService(Repository repo)"},
				{"method", "create", "OrderService", "OrderService", "Repository repo", "public static OrderService create(Repository repo)"},
				{"method", "find", "OrderService", "Order", "String id", "public Order find(String id)"},
				{"method", "sorted", "OrderService", "List<T>", "List<T> items", "public static <T> List<T> sorted(List<T> items)"},
				{"interface", "Auditable", "", "", "", ""},
				{"method", "audit", "Auditable", "String", "Order order", "String audit(Order order);"},
				{"type", "Status", "", "", "", ""},
				{"class", "Point", "", "", "", ""},
				{"method", "sum", "Point", "int", "", "int sum()"},
			},
			calls: []call{
				{"HashMap", "OrderService"}, {"TreeMap", "OrderService"}, {"Builder", "OrderService"}, {"build", "OrderService"},
				{"OrderService", "create"}, {"get", "find"}, {"validate", "find"}, {"stream", "sorted"}, {"sorted", "sorted"}, {"toList", "sorted"},
			},
		},
		{
			lang: "ruby",
			src: `module Billing
  class Invoice < Base
    TAX_RATE = 0.2

    def initialize(lines, customer: nil)
      @lines = lines
    end

    def total = subtotal

    def self.build(attrs)
      new(attrs.fetch(:lines))
    end

    def <=>(other)
      total.<=>(other.total)
    end
  end
end

class Billing::Receipt
  def to_s
    format("receipt %s", @id)
  end
end
`,
			defs: []def{
				{"module", "Billing", "", "", "", ""},
				{"class", "Invoice", "Billing", "", "", ""},
				{"constant", "TAX_RATE", "Invoice", "", "", ""},
				{"method", "initialize", "Invoice", "", "lines, customer: nil", "def initialize(lines, customer: nil)"},
				{"method", "total", "Invoice", "", "", "def total = subtotal"},
				{"method", "build", "Invoice", "", "attrs", "def self.build(attrs)"},
				{"method", "<=>", "Invoice", "", "other", "def <=>(other)"},
				{"class", "Receipt", "", "", "", ""},
				{"method", "to_s", "Receipt", "", "", "def to_s"},
			},
			calls: []call{{"new", "build"}, {"fetch", "build"}, {"<=>", "<=>"}, {"total", "<=>"}, {"format", "to_s"}},
		},
		{
			lang: "php",
			src: `<?php
namespace App\Billing;

interface Payable {
    public function pay(float $amount): bool;
}

trait Loggable {
    protected function log(string $msg): void {
        error_log($msg);
    }
}

class Invoice implements Payable {
    use Loggable;

    public static function create(): static {
        return new static();
    }

    public function pay(float $amount): bool {
        $this->log("paid");
        $this->notifier?->send($amount);
        return self::validate($amount);
    }

    public static function validate(float $amount): ?bool {
        return \App\Support\positive($amount);
    }
}

enum Status: string {
    case Open = 'open';
}

function make_invoice(): Invoice {
    $invoice = new Invoice(new \App\Mail\Notifier(), new namespace\Clock());
    namespace\audit($invoice);
    return $invoice;
}
`,
			defs: []def{
				{"interface", "Payable", "", "", "", ""},
				{"method", "pay", "Payable", "bool", "float $amount", "public function pay(float $amount): bool;"},
				{"trait", "Loggable", "", "", "", ""},
				{"method", "log", "Loggable", "void", "string $msg", "protected function log(string $msg): void"},
				{"class", "Invoice", "", "", "", ""},
				{"method", "create", "Invoice", "static", "", "public static function create(): static"},
				{"method", "pay", "Invoice", "bool", "float $amount", "public function pay(float $amount): bool"},
				{"method", "validate", "Invoice", "?bool", "float $amount", "public static function validate(float $amount): ?bool"},
				{"type", "Status", "", "", "", ""},
				{"enum_member", "Open", "Status", "", "", ""},
				{"function", "make_invoice", "", "Invoice", "", "function make_invoice(): Invoice"},
			},
			calls: []call{
				{"error_log", "log"}, {"log", "pay"}, {"send", "pay"}, {"validate", "pay"}, {"positive", "validate"},
				{"Invoice", "make_invoice"}, {"Notifier", "make_invoice"}, {"Clock", "make_invoice"}, {"audit", "make_invoice"},
			},
		},
		{
			lang: "javascript",
			src: `const API_URL = "/api";

const fetchJSON = async (path) => {
  const res = await fetch(API_URL + path);
  return res.json();
};

const double = x => x * 2;

function render(items) {
  return items.map(double).join(",");
}

const handlers = {
  save: () => fetchJSON("/save"),
  load: function (id) {
    return fetchJSON("/load/" + id);
  },
};

module.exports.start = function () {
  handlers.save();
  render([1, 2]);
};

class Store {
  reset = () => render([]);
  #compute() {
    return this.reset();
  }
  refresh() {
    this.onChange = () => render([]);
    this.#compute();
  }
}
`,
			defs: []def{
				{"function", "fetchJSON", "", "", "path", "async (path) =>"},
				{"function", "double", "", "", "x", "x =>"},
				{"function", "render", "", "", "items", "function render(items)"},
				{"function", "save", "", "", "", "() =>"},
				{"function", "load", "", "", "id", "function (id)"},
				{"function", "start", "", "", "", "function ()"},
				{"class", "Store", "", "", "", ""},
				{"method", "reset", "Store", "", "", "() =>"},
				{"method", "#compute", "Store", "", "", "#compute()"},
				{"method", "refresh", "Store", "", "", "refresh()"},
				{"function", "onChange", "refresh", "", "", "() =>"},
			},
			calls: []call{
				{"fetch", "fetchJSON"}, {"json", "fetchJSON"}, {"map", "render"}, {"join", "render"},
				{"fetchJSON", "save"}, {"fetchJSON", "load"}, {"save", "start"}, {"render", "start"}, {"render", "reset"},
				{"reset", "#compute"}, {"render", "onChange"}, {"#compute", "refresh"},
			},
		},
		{
			lang: "typescript",
			src: `interface Props {
  title: string;
}

export const formatTitle = (props: Props): string => props.title.trim();

export const loadAll = async function (ids: string[]): Promise<Props[]> {
  return Promise.all(ids.map((id) => fetchProps(id)));
};

export function fetchProps(id: string): Promise<Props> {
  return request("/props/" + id);
}

export const isProps = (v: unknown): v is Props => typeof v === "object";

export function assertProps(v: unknown): asserts v is Props {
  if (!isProps(v)) throw new Error("not props");
}

export type Status = "open" | "closed";

export abstract class Repo {
  private cache = new Map<string, Props>();
  protected load = async (id: string): Promise<Props> => fetchProps(id);
  #reset = function () {
    clear();
  };
  refresh(): void {
    this.#reset();
  }
}
`,
			defs: []def{
				{"interface", "Props", "", "", "", ""},
				{"function", "formatTitle", "", "string", "props: Props", "(props: Props): string =>"},
				{"function", "loadAll", "", "Promise<Props[]>", "ids: string[]", "async function (ids: string[]): Promise<Props[]>"},
				{"function", "fetchProps", "", "Promise<Props>", "id: string", "function fetchProps(id: string): Promise<Props>"},
				{"function", "isProps", "", "boolean", "v: unknown", "(v: unknown): v is Props =>"},
				{"function", "assertProps", "", "void", "v: unknown", "function assertProps(v: unknown): asserts v is Props"},
				{"type", "Status", "", "", "", ""},
				{"class", "Repo", "", "", "", ""},
				{"method", "load", "Repo", "Promise<Props>", "id: string", "async (id: string): Promise<Props> =>"},
				{"method", "#reset", "Repo", "", "", "function ()"},
				{"method", "refresh", "Repo", "void", "", "refresh(): void"},
			},
			calls: []call{
				{"trim", "formatTitle"}, {"all", "loadAll"}, {"map", "loadAll"}, {"fetchProps", "loadAll"}, {"request", "fetchProps"},
				{"isProps", "assertProps"}, {"fetchProps", "load"}, {"clear", "#reset"}, {"#reset", "refresh"},
			},
		},
		{
			lang: "tsx",
			src: `type Props = { items: string[] };

export const List = ({ items }: Props) => (
  <ul>{items.map((item) => <Item key={item} label={item} />)}</ul>
);

export const Item = ({ label }: { label: string }) => {
  const onClick = () => track(label);
  return <li onClick={onClick}>{label}</li>;
};

export default function App() {
  return <List items={load()} />;
}

export class Counter extends React.Component {
  increment = () => this.setState({ n: 1 });
  render() {
    return <button onClick={this.increment}>+</button>;
  }
}
`,
			defs: []def{
				{"type", "Props", "", "", "", ""},
				{"function", "List", "", "", "{ items }: Props", "({ items }: Props) =>"},
				{"function", "Item", "", "", "{ label }: { label: string }", "({ label }: { label: string }) =>"},
				{"function", "onClick", "Item", "", "", "() =>"},
				{"function", "App", "", "", "", "function App()"},
				{"class", "Counter", "", "", "", ""},
				{"method", "increment", "Counter", "", "", "() =>"},
				{"method", "render", "Counter", "", "", "render()"},
			},
			calls: []call{
				{"map", "List"}, {"track", "onClick"}, {"load", "App"}, {"setState", "increment"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			t.Parallel()
			syms, refs := Extract(tc.src, tc.lang)
			var defs []def
			for _, s := range syms {
				d := def{s.Kind, s.Name, "", s.ReturnType, s.Params, s.Signature}
				if s.ParentIdx >= 0 {
					d.Parent = syms[s.ParentIdx].Name
				}
				defs = append(defs, d)
			}
			assert.Equal(t, tc.defs, defs)
			var calls []call
			for _, r := range refs {
				require.Equal(t, "call", r.Kind, "ref %s", r.RefName)
				c := call{Name: r.RefName}
				if r.ContainingSymIdx >= 0 {
					c.In = syms[r.ContainingSymIdx].Name
				}
				calls = append(calls, c)
			}
			assert.Equal(t, tc.calls, calls)
		})
	}
}

// TestExtract_OneNamePerCallAndTypedef checks calls and typedefs that a tags
// query can record under a name the code does not call or define, or not
// record at all.
// Failures prevented: a pattern that names no field tags every child of that
// type, so `store.find(key)` records a call to `store`, `HashMap::new()` a
// call to `HashMap`, and `typedef sqlite3_int64 i64` a definition of
// `sqlite3_int64`; and gotreesitter v0.59.0 parses some calls with explicit
// type arguments (`decode[Row](raw)`, `await invoke<Row[]>(cmd)`) with another
// node as the call's function, so the patterns copied from it record no call.
func TestExtract_OneNamePerCallAndTypedef(t *testing.T) {
	t.Parallel()
	const typescript = `async function load(): Promise<void> {
  const rows = await invoke<Row[]>("read");
  const user = await client.get<User>("/me");
  if (!config.has<boolean>("enabled")) return;
  if (!ready<boolean>()) return;
  render(rows, user);
}
`
	const typedefs = `typedef sqlite3_int64 i64;
typedef struct store { int n; } store_t;
typedef unsigned short u_short, ushort;
`
	for _, tc := range []struct {
		lang, src string
		defs      []string // "kind name", in the order Extract returns them
		calls     []string
	}{
		{
			lang: "go",
			src: `package main

func load() {
	store := runtime.NewStore[state]()
	cache, _ := lru.New[string, *Entry](64)
	rows := decode[Row](raw)
	use(merge[Row](rows, cache), store)
}
`,
			defs:  []string{"function load"},
			calls: []string{"NewStore", "New", "decode", "use", "merge"},
		},
		{
			lang: "python",
			src: `def load(store):
    rows = store.find("a")
    self.cache.put(rows)
    return Store.build(rows)
`,
			defs:  []string{"function load"},
			calls: []string{"find", "put", "build"},
		},
		{lang: "typescript", src: typescript, defs: []string{"function load"}, calls: []string{"invoke", "get", "has", "ready", "render"}},
		{lang: "tsx", src: typescript, defs: []string{"function load"}, calls: []string{"invoke", "get", "has", "ready", "render"}},
		{
			lang: "rust",
			src: `fn load() {
    let cache = HashMap::new();
    std::mem::swap(&mut a, &mut b);
    Self::store(cache);
}
`,
			defs:  []string{"function load"},
			calls: []string{"new", "swap", "store"},
		},
		{lang: "c", src: typedefs, defs: []string{"type i64", "type store", "type store_t", "type u_short", "type ushort"}},
		{lang: "cpp", src: typedefs, defs: []string{"type i64", "type store", "type store_t", "type u_short", "type ushort"}},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Parallel()
			syms, refs := Extract(tc.src, tc.lang)
			var defs, calls []string
			for _, s := range syms {
				defs = append(defs, s.Kind+" "+s.Name)
			}
			for _, r := range refs {
				calls = append(calls, r.RefName)
			}
			assert.Equal(t, tc.defs, defs)
			assert.Equal(t, tc.calls, calls)
		})
	}
}

func TestExtract_AllLanguages(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"go":         "package main\nfunc main() {}",
		"python":     "def main():\n    pass",
		"javascript": "function main() {}",
		"typescript": "function main(): void {}",
		"tsx":        "function App(): JSX.Element { return <div/>; }",
		"rust":       "fn main() {}",
		"c":          "int main() { return 0; }",
		"cpp":        "int main() { return 0; }",
		"java":       "class Main { void main() {} }",
		"ruby":       "def main\nend",
		"php":        "<?php function main() {}",
	}

	for lang, src := range cases {
		t.Run(lang, func(t *testing.T) {
			t.Parallel()
			syms, _ := Extract(src, lang)
			if len(syms) == 0 {
				t.Errorf("Extract(%q, %q) returned no symbols", src, lang)
			}
		})
	}
}

func TestAssignParents_Nesting(t *testing.T) {
	t.Parallel()

	syms := []Symbol{
		{Name: "outer", startByte: 0, endByte: 100, ParentIdx: -1},
		{Name: "inner", startByte: 10, endByte: 50, ParentIdx: -1},
		{Name: "sibling", startByte: 60, endByte: 90, ParentIdx: -1},
	}

	assignParents(syms)

	// inner should be child of outer
	if syms[1].ParentIdx != 0 {
		t.Errorf("inner ParentIdx = %d, want 0 (outer)", syms[1].ParentIdx)
	}
	// sibling should be child of outer
	if syms[2].ParentIdx != 0 {
		t.Errorf("sibling ParentIdx = %d, want 0 (outer)", syms[2].ParentIdx)
	}
	// outer should have no parent
	if syms[0].ParentIdx != -1 {
		t.Errorf("outer ParentIdx = %d, want -1", syms[0].ParentIdx)
	}
}

func TestAssignContainingSymbols(t *testing.T) {
	t.Parallel()

	syms := []Symbol{
		{Name: "outer", startByte: 0, endByte: 100},
		{Name: "inner", startByte: 20, endByte: 60},
	}
	refs := []Ref{
		{RefName: "a", ContainingSymIdx: -1},
		{RefName: "b", ContainingSymIdx: -1},
		{RefName: "c", ContainingSymIdx: -1},
	}
	startBytes := []uint32{30, 70, 200}

	assignContainingSymbols(syms, refs, startBytes)

	// ref at byte 30 is inside both outer and inner; inner is narrower
	if refs[0].ContainingSymIdx != 1 {
		t.Errorf("ref a ContainingSymIdx = %d, want 1 (inner)", refs[0].ContainingSymIdx)
	}
	// ref at byte 70 is inside outer only
	if refs[1].ContainingSymIdx != 0 {
		t.Errorf("ref b ContainingSymIdx = %d, want 0 (outer)", refs[1].ContainingSymIdx)
	}
	// ref at byte 200 is outside all symbols
	if refs[2].ContainingSymIdx != -1 {
		t.Errorf("ref c ContainingSymIdx = %d, want -1", refs[2].ContainingSymIdx)
	}
}

// TestExtract_Go_ReturnType checks the return type of a function, a method and
// an interface method.
// Failure prevented: an interface method, which has no body, gets no return
// type and `returns:` search misses it, or a method's return type starts at
// its receiver (`Serve() bool`).
func TestExtract_Go_ReturnType(t *testing.T) {
	t.Parallel()
	src := `package main

func add(a, b int) int {
	return a + b
}

func (s *Server) Serve() bool { return true }

type Store interface {
	Get(key string) (string, error)
}
`
	syms, _ := Extract(src, "go")
	got := map[string]string{}
	for _, s := range syms {
		got[s.Name] = s.ReturnType
	}
	for name, want := range map[string]string{"add": "int", "Serve": "bool", "Get": "(string, error)"} {
		if got[name] != want {
			t.Errorf("%s ReturnType = %q, want %q", name, got[name], want)
		}
	}
}

func TestExtract_Rust_ReturnType(t *testing.T) {
	t.Parallel()
	src := `struct Config { name: String }

fn create() -> Config {
    Config { name: String::new() }
}
`
	syms, _ := Extract(src, "rust")
	for _, s := range syms {
		if s.Name == "create" {
			if !strings.Contains(s.ReturnType, "Config") {
				t.Errorf("create ReturnType = %q, want contains 'Config'", s.ReturnType)
			}
			return
		}
	}
	t.Fatal("did not find create function")
}

func TestExtract_TypeScript_ReturnType(t *testing.T) {
	t.Parallel()
	src := `function greet(name: string): string {
    return name;
}
`
	syms, _ := Extract(src, "typescript")
	for _, s := range syms {
		if s.Name == "greet" {
			if !strings.Contains(s.ReturnType, "string") {
				t.Errorf("greet ReturnType = %q, want contains 'string'", s.ReturnType)
			}
			return
		}
	}
	t.Fatal("did not find greet function")
}

func TestExtract_C_ReturnType(t *testing.T) {
	t.Parallel()
	src := `int add(int a, int b) {
    return a + b;
}
`
	syms, _ := Extract(src, "c")
	for _, s := range syms {
		if s.Name == "add" {
			if !strings.Contains(s.ReturnType, "int") {
				t.Errorf("add ReturnType = %q, want contains 'int'", s.ReturnType)
			}
			return
		}
	}
	t.Fatal("did not find add function")
}

// TestExtract_LargeFile extracts generated Go files of 1,000 and 4,000 methods
// and compares how long each takes.
// Failure prevented: Extract's time grows with the square of a file's function
// count, so one generated file at ParseSymbols' 1 MiB limit takes 16 s instead
// of 150 ms, and a repository of them does not finish its first index. Looking
// each function's node up from the root of the tree did that on gotreesitter
// v0.59.0: 4,000 methods took 19 times as long as 1,000. They now take 4 times
// as long.
func TestExtract_LargeFile(t *testing.T) {
	if testing.Short() {
		t.Skip("parses 650 KiB of generated source: seconds under -race")
	}
	// Not parallel: the assertion compares two timings.
	extract := func(methods int) time.Duration {
		var b strings.Builder
		b.WriteString("package main\n\n")
		for i := range methods {
			fmt.Fprintf(&b, "func (s *Server) Handle%[1]d(ctx context.Context, req *Request%[1]d) (*Response%[1]d, error) {\n\treturn s.impl.Handle%[1]d(ctx, req)\n}\n\n", i)
		}
		start := time.Now()
		syms, _ := Extract(b.String(), "go")
		elapsed := time.Since(start)
		require.Len(t, syms, methods)
		return elapsed
	}
	extract(10) // the first call loads the grammar and analyzes the tags query
	small := extract(1000)
	// Three tries, so one slow run on a busy machine does not fail the test.
	var large time.Duration
	for range 3 {
		if large = extract(4000); large < 10*small {
			return
		}
	}
	t.Errorf("4,000 methods took %s and 1,000 took %s: over 10 times as long for 4 times the code", large, small)
}

// TestExtract_ParseMemoryIsReleased checks that a parse's memory is released
// once Extract returns.
// Failure prevented: memory from large parses stays live, and a first-time
// index of a big repository runs out of memory. gotreesitter v0.13.0 keeps up
// to four released parse arenas with room for up to 2M nodes each: after this
// test's three parses, 75 MiB was still live on v0.13.0 and 4 MiB on v0.59.0.
func TestExtract_ParseMemoryIsReleased(t *testing.T) {
	if testing.Short() {
		t.Skip("parses 192 KiB of generated source: seconds under -race")
	}
	// Not parallel: the assertion reads the process-wide heap, and this
	// package's parallel tests start only after its sequential tests finish.
	sources := []struct{ lang, function string }{
		{"go", "func handler%[1]d(items []int) (int, error) {\n\ttotal := 0\n\tfor _, v := range items {\n\t\ttotal += v * %[1]d\n\t}\n\treturn total, nil\n}\n\n"},
		{"python", "def handler%[1]d(items):\n    return sum(v * %[1]d for v in items if v %% 2 == 0)\n\n\n"},
		{"typescript", "export function handler%[1]d(items: number[]): number {\n  return items.filter((v) => v %% 2 === 0).reduce((a, v) => a + v * %[1]d, 0);\n}\n\n"},
	}
	liveHeap := func() int64 {
		// Twice: sync.Pool keeps its objects through one GC.
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc)
	}

	// A small parse in each language first, so state built on first use is not
	// counted as memory a parse keeps.
	for _, s := range sources {
		Extract(fmt.Sprintf(s.function, 0), s.lang)
	}
	before := liveHeap()
	for _, s := range sources {
		var b strings.Builder
		n := 0
		for ; b.Len() < 64<<10; n++ {
			fmt.Fprintf(&b, s.function, n)
		}
		if syms, _ := Extract(b.String(), s.lang); len(syms) < n {
			t.Errorf("%s: extracted %d symbols from %d functions; a partial parse makes the heap check meaningless", s.lang, len(syms), n)
		}
	}
	if grew := liveHeap() - before; grew > 32<<20 {
		t.Errorf("live heap grew %d MiB after parsing three 64 KiB files; Extract must not keep parse memory once it returns", grew>>20)
	}
}

func TestExtract_MalformedSource(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		lang string
	}{
		{"unclosed_brace", "package main\nfunc main() {", "go"},
		{"truncated_function", "package main\nfunc ma", "go"},
		{"random_garbage", "asd;flkj @#$ }{[]", "go"},
		{"empty_class", "class {", "javascript"},
		{"partial_struct", "struct Foo {", "rust"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// must not panic — result can be nil or non-nil
			syms, refs := Extract(tc.src, tc.lang)
			_ = syms
			_ = refs
		})
	}
}
