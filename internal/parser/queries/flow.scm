; Symbol extraction for Flow-annotated JavaScript (internal/parser/flow grammar).
; Captures the same declarations as typescript.scm under Flow's node names, plus
; component and hook syntax.

(function_declaration
  name: (identifier) @symbol.name) @symbol.function

(declare_function
  id: (identifier) @symbol.name) @symbol.function

(component_declaration
  id: (identifier) @symbol.name) @symbol.function

(hook_declaration
  id: (identifier) @symbol.name) @symbol.function

(class_declaration
  name: (identifier) @symbol.name) @symbol.class

(declare_class
  id: (identifier) @symbol.name) @symbol.class

(interface_declaration
  id: (identifier) @symbol.name) @symbol.interface

(declare_interface
  id: (identifier) @symbol.name) @symbol.interface

(type_alias
  id: (identifier) @symbol.name) @symbol.type

(declare_type_alias
  id: (identifier) @symbol.name) @symbol.type

(opaque_type
  id: (identifier) @symbol.name) @symbol.type

(declare_opaque_type
  id: (identifier) @symbol.name) @symbol.type

(class_declaration
  body: (class_body
    (method_definition
      name: (property_identifier) @symbol.name) @symbol.method))

; Arrow functions: const foo = () => {}
(lexical_declaration
  (variable_declarator
    name: (identifier) @symbol.name
    value: (arrow_function))) @symbol.function

(export_statement
  (lexical_declaration
    (variable_declarator
      name: (identifier) @symbol.name
      value: (arrow_function)))) @symbol.function

(export_statement
  declaration: (function_declaration
    name: (identifier) @symbol.name)) @symbol.function

(import_statement
  source: (string) @import.path)
