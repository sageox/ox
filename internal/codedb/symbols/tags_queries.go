package symbols

// Tree-sitter tags queries for the languages Extract parses. Except for the
// patterns that the comments on goTagsQuery, javaTagsQuery, rubyTagsQuery and
// phpTagsQuery name as ox's, the patterns are copied from
// gotreesitter v0.59.0, grammars/tags_query_infer.go
// (inferredTagsQueryOverrides): the text grammars.ResolveTagsQuery returned
// for these languages. gotreesitter is MIT licensed, Copyright (c) 2026
// Oscar Villavicencio. ox keeps its own copy because gotreesitter's
// per-language grammar packages carry no tags queries; only its catch-all
// grammars package does, and importing that package compiles every bundled
// grammar into ox, GPL-3.0 ones included.

// goTagsQuery ends with two patterns that ox adds, one for const and one for
// var. The copied patterns tag no const or var declarations, so without
// them Go consts and vars drop out of CodeDB. They name no field: with
// `name:`, gotreesitter v0.59.0 returns only the first name of a const spec
// such as `const w, h = 1, 2`.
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
`

const pythonTagsQuery = `
(function_definition (identifier) @name) @definition.function
(class_definition (identifier) @name) @definition.class
(call (identifier) @name) @reference.call
(call (attribute (identifier) @name)) @reference.call
`

const javascriptTagsQuery = `
(function_declaration (identifier) @name) @definition.function
(method_definition (property_identifier) @name) @definition.method
(class_declaration (identifier) @name) @definition.class
(call_expression (identifier) @name) @reference.call
(call_expression (member_expression (property_identifier) @name)) @reference.call
`

// typescriptTagsQuery serves both the typescript and tsx grammars.
const typescriptTagsQuery = `
(function_declaration (identifier) @name) @definition.function
(method_definition (property_identifier) @name) @definition.method
(class_declaration (type_identifier) @name) @definition.class
(interface_declaration (type_identifier) @name) @definition.interface
(enum_declaration (identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (member_expression (property_identifier) @name)) @reference.call
`

const rustTagsQuery = `
(function_item (identifier) @name) @definition.function
(function_signature_item (identifier) @name) @definition.function
(struct_item (type_identifier) @name) @definition.type
(enum_item (type_identifier) @name) @definition.type
(trait_item (type_identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (field_expression (field_identifier) @name)) @reference.call
(call_expression (scoped_identifier (identifier) @name)) @reference.call
(macro_invocation (identifier) @name) @reference.call
`

const cTagsQuery = `
(function_definition (function_declarator (identifier) @name)) @definition.function
(function_definition (function_declarator (field_identifier) @name)) @definition.function
(type_definition (type_identifier) @name) @definition.type
(struct_specifier (type_identifier) @name) @definition.type
(call_expression (identifier) @name) @reference.call
(call_expression (field_expression (field_identifier) @name)) @reference.call
`

const cppTagsQuery = `
(function_definition (function_declarator (identifier) @name)) @definition.function
(function_definition (function_declarator (field_identifier) @name)) @definition.function
(type_definition (type_identifier) @name) @definition.type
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
