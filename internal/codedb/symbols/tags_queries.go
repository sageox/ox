package symbols

// Tree-sitter tags queries for the languages Extract parses. Except for the
// two patterns goTagsQuery's comment names, the patterns are copied from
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
