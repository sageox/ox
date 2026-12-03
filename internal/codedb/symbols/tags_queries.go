package symbols

// Tree-sitter tags queries for the languages Extract parses. Except for the
// patterns that a query's comment names as ox's, the patterns are copied from
// gotreesitter v0.59.0, grammars/tags_query_infer.go
// (inferredTagsQueryOverrides): the text grammars.ResolveTagsQuery returned
// for these languages. gotreesitter is MIT licensed, Copyright (c) 2026
// Oscar Villavicencio. ox keeps its own copy because gotreesitter's
// per-language grammar packages carry no tags queries; only its catch-all
// grammars package does, and importing that package compiles every bundled
// grammar into ox, GPL-3.0 ones included.

// goTagsQuery ends with six patterns that ox adds. The first two tag const and
// var declarations, which the copied patterns leave out. They name no field:
// with `name:`, gotreesitter v0.59.0 returns only the first name of a const
// spec such as `const w, h = 1, 2`. The last four tag the calls with explicit
// type arguments that gotreesitter v0.59.0 parses as a call of an index
// expression (`decode[Row](raw)`) or as a conversion to a generic type
// (`lru.New[string, *Entry](64)`), which the copied call patterns miss. They
// also match those two forms where no function is instantiated:
// `handlers[i](x)` records a call to `handlers`, and the conversion
// `Set[int](x)` a call to `Set`.
const goTagsQuery = `
(function_declaration name: (identifier) @name) @definition.function
(method_declaration name: (field_identifier) @name) @definition.method
(type_spec name: (type_identifier) @name type: (struct_type)) @definition.struct
(type_spec name: (type_identifier) @name type: (interface_type)) @definition.interface
(type_spec name: (type_identifier) @name type: [(type_identifier) (qualified_type) (generic_type) (pointer_type) (array_type) (slice_type) (map_type) (channel_type) (function_type) (parenthesized_type)]) @definition.type
(type_alias name: (type_identifier) @name) @definition.type
(method_elem name: (field_identifier) @name) @definition.method
(call_expression function: (identifier) @name) @reference.call
(call_expression function: (selector_expression field: (field_identifier) @name)) @reference.call
(const_spec (identifier) @name) @definition.constant
(var_spec (identifier) @name) @definition.variable
(call_expression function: (index_expression operand: (identifier) @name)) @reference.call
(call_expression function: (index_expression operand: (selector_expression field: (field_identifier) @name))) @reference.call
(type_conversion_expression type: (generic_type type: (type_identifier) @name)) @reference.call
(type_conversion_expression type: (generic_type type: (qualified_type name: (type_identifier) @name))) @reference.call
`

// pythonTagsQuery's last pattern is ox's. It replaces the copied
// `(call (attribute (identifier) @name))`, which also matched the receiver:
// `store.find(key)` recorded calls to `store` and `find`.
const pythonTagsQuery = `
(function_definition (identifier) @name) @definition.function
(class_definition (identifier) @name) @definition.class
(call (identifier) @name) @reference.call
(call function: (attribute attribute: (identifier) @name)) @reference.call
`

// functionValueTagsPatterns tag a function bound to a name: by a declaration
// (`const Card = () => <div/>`), an assignment (`exports.load = function () {}`)
// or an object key (`{ save: () => {} }`). The copied patterns tag only
// function declarations, so React components and handlers written this way
// were not symbols. tree-sitter-javascript's tags.scm tags the same three
// forms but captures the declarator, assignment or pair. These capture the
// function itself, because the params, signature and return type are read from
// the captured node; the symbol's position still comes from @name.
const functionValueTagsPatterns = `
(variable_declarator name: (identifier) @name value: [(arrow_function) (function_expression)] @definition.function)
(assignment_expression left: [(identifier) @name (member_expression property: (property_identifier) @name)] right: [(arrow_function) (function_expression)] @definition.function)
(pair key: (property_identifier) @name value: [(arrow_function) (function_expression)] @definition.function)
`

// javascriptTagsQuery ends with ox's additions: a private method
// (`#compute() {}`) and a call to a private member (`this.#reset()`), which the
// copied patterns miss because they name only public property names; a class
// field holding a function (`handleClick = () => {}`), tagged as a method of
// its class; then functionValueTagsPatterns. Like those, the class field
// pattern captures the function itself.
const javascriptTagsQuery = `
(function_declaration (identifier) @name) @definition.function
(method_definition (property_identifier) @name) @definition.method
(class_declaration (identifier) @name) @definition.class
(call_expression (identifier) @name) @reference.call
(call_expression (member_expression (property_identifier) @name)) @reference.call
(method_definition (private_property_identifier) @name) @definition.method
(call_expression (member_expression (private_property_identifier) @name)) @reference.call
(field_definition property: [(property_identifier) (private_property_identifier)] @name value: [(arrow_function) (function_expression)] @definition.method)
` + functionValueTagsPatterns

// typescriptTagsQuery serves both the typescript and tsx grammars. It ends
// with ox's additions: four patterns for a call with explicit type arguments
// after `await` or a unary operator; private methods and calls to private
// members, as javascriptTagsQuery has, including the await and unary forms;
// type aliases and abstract classes, which the copied patterns leave out; a
// class field holding a function, tagged as a method of its class like
// javascriptTagsQuery's; then functionValueTagsPatterns. gotreesitter v0.59.0 parses
// `await invoke<Row[]>(cmd)` and `!config.has<boolean>(key)` with the await or
// unary expression as the call's function, which the copied patterns miss.
const typescriptTagsQuery = `
(function_declaration (identifier) @name) @definition.function
(method_definition (property_identifier) @name) @definition.method
(class_declaration (type_identifier) @name) @definition.class
(interface_declaration (type_identifier) @name) @definition.interface
(enum_declaration (identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (member_expression (property_identifier) @name)) @reference.call
(call_expression function: (await_expression (identifier) @name)) @reference.call
(call_expression function: (await_expression (member_expression property: (property_identifier) @name))) @reference.call
(call_expression function: (unary_expression argument: (identifier) @name)) @reference.call
(call_expression function: (unary_expression argument: (member_expression property: (property_identifier) @name))) @reference.call
(method_definition (private_property_identifier) @name) @definition.method
(call_expression (member_expression (private_property_identifier) @name)) @reference.call
(call_expression function: (await_expression (member_expression property: (private_property_identifier) @name))) @reference.call
(call_expression function: (unary_expression argument: (member_expression property: (private_property_identifier) @name))) @reference.call
(type_alias_declaration name: (type_identifier) @name) @definition.type
(abstract_class_declaration name: (type_identifier) @name) @definition.class
(public_field_definition name: [(property_identifier) (private_property_identifier)] @name value: [(arrow_function) (function_expression)] @definition.method)
` + functionValueTagsPatterns

// rustTagsQuery's scoped call pattern is ox's. It replaces the copied
// `(call_expression (scoped_identifier (identifier) @name))`, which also
// matched the path: `HashMap::new()` recorded calls to `HashMap` and `new`.
const rustTagsQuery = `
(function_item (identifier) @name) @definition.function
(function_signature_item (identifier) @name) @definition.function
(struct_item (type_identifier) @name) @definition.type
(enum_item (type_identifier) @name) @definition.type
(trait_item (type_identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (field_expression (field_identifier) @name)) @reference.call
(call_expression function: (scoped_identifier name: (identifier) @name)) @reference.call
(macro_invocation (identifier) @name) @reference.call
`

// cTagsQuery's typedef pattern is ox's. It replaces the copied
// `(type_definition (type_identifier) @name)`, which also matched the aliased
// type: `typedef sqlite3_int64 i64` recorded definitions of `sqlite3_int64`
// and `i64`.
const cTagsQuery = `
(function_definition (function_declarator (identifier) @name)) @definition.function
(function_definition (function_declarator (field_identifier) @name)) @definition.function
(type_definition declarator: (type_identifier) @name) @definition.type
(struct_specifier (type_identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (field_expression (field_identifier) @name)) @reference.call
`

// cppTagsQuery's typedef pattern is ox's, for the reason cTagsQuery's is.
const cppTagsQuery = `
(function_definition (function_declarator (identifier) @name)) @definition.function
(function_definition (function_declarator (field_identifier) @name)) @definition.function
(type_definition declarator: (type_identifier) @name) @definition.type
(class_specifier (type_identifier) @name) @definition.class
(struct_specifier (type_identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (field_expression (field_identifier) @name)) @reference.call
`

// javaTagsQuery ends with six patterns that ox adds. The first replaces the
// copied `(method_invocation (identifier) @name) @reference.call`, which also
// matched the receiver: `orders.get(id)` recorded calls to `orders` and
// `get`. The second tags records, which the copied patterns leave out. The
// last four record `new Foo(...)`, `new Foo<>(...)` and their qualified forms
// (`new Request.Builder()`) as calls to `Foo` or `Builder`, the name a
// constructor is recorded under; the trailing `.` anchor keeps the qualifier
// out.
const javaTagsQuery = `
(method_declaration (identifier) @name) @definition.method
(class_declaration (identifier) @name) @definition.class
(interface_declaration (identifier) @name) @definition.interface
(enum_declaration (identifier) @name) @definition.type
(constructor_declaration (identifier) @name) @definition.constructor
(method_invocation name: (identifier) @name) @reference.call
(record_declaration name: (identifier) @name) @definition.class
(object_creation_expression type: (type_identifier) @name) @reference.call
(object_creation_expression type: (generic_type (type_identifier) @name)) @reference.call
(object_creation_expression type: (scoped_type_identifier (type_identifier) @name .)) @reference.call
(object_creation_expression type: (generic_type (scoped_type_identifier (type_identifier) @name .))) @reference.call
`

// rubyTagsQuery ends with six patterns that ox adds. The first two replace
// the copied `(method (identifier) @name)` and `(singleton_method
// (identifier) @name)`, which matched any identifier child: `def total = sum`
// recorded a second method, `sum`, and a method named by an operator or a
// setter (`def <=>(other)`, `def name=(value)`) recorded none. The next two
// tag classes and modules named with `::` (`class Billing::Receipt`). The
// last two tag method calls, which the copied patterns leave out: by name,
// and by operator in an explicit call such as `a.<=>(b)`. A call with no
// receiver, arguments or parentheses (`notify_admin`) parses as a bare
// identifier, as a local variable does, so it records no call.
const rubyTagsQuery = `
(class (constant) @name) @definition.class
(module (constant) @name) @definition.module
(assignment left: (constant) @name) @definition.constant
(method name: (_) @name) @definition.method
(singleton_method name: (_) @name) @definition.method
(class name: (scope_resolution name: (constant) @name)) @definition.class
(module name: (scope_resolution name: (constant) @name)) @definition.module
(call method: (identifier) @name) @reference.call
(call method: (operator) @name) @reference.call
`

// phpTagsQuery ends with nine call patterns that ox adds; the copied
// patterns tag no calls. A namespaced name such as `\App\helpers\audit($x)`
// or `namespace\audit($x)` records its last segment, `audit`. `new Invoice()`
// records a call to `Invoice`; `new self`, `new static` and `new parent` name
// no class and record none.
const phpTagsQuery = `
(function_definition (name) @name) @definition.function
(method_declaration (name) @name) @definition.method
(class_declaration (name) @name) @definition.class
(interface_declaration (name) @name) @definition.interface
(trait_declaration (name) @name) @definition.trait
(enum_declaration (name) @name) @definition.type
(enum_case (name) @name) @definition.enum_member
(function_call_expression function: (name) @name) @reference.call
(function_call_expression function: (qualified_name (name) @name)) @reference.call
(function_call_expression function: (relative_name (name) @name)) @reference.call
(member_call_expression name: (name) @name) @reference.call
(nullsafe_member_call_expression name: (name) @name) @reference.call
(scoped_call_expression name: (name) @name) @reference.call
((object_creation_expression (name) @name) @reference.call (#not-any-of? @name "self" "static" "parent"))
(object_creation_expression (qualified_name (name) @name)) @reference.call
(object_creation_expression (relative_name (name) @name)) @reference.call
`
