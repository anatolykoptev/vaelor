(call_expression
  function: (identifier) @call.function)

(call_expression
  function: (member_expression
    property: (property_identifier) @call.method))

; Function references passed as arguments — heuristic argref.
(call_expression
  arguments: (arguments
    (identifier) @call.argref))

; Qualified function references passed as arguments.
(call_expression
  arguments: (arguments
    (member_expression
      property: (property_identifier) @call.argref_method)))

; Function references in object literal values.
(pair
  value: (identifier) @call.argref)

(pair
  value: (member_expression
    property: (property_identifier) @call.argref_method))

; Function references in arrays.
(array
  (identifier) @call.argref)

(array
  (member_expression
    property: (property_identifier) @call.argref_method))

; Function references on assignment right-hand sides, including
; Foo.prototype.x = handler.
(assignment_expression
  right: (identifier) @call.argref)

(assignment_expression
  right: (member_expression
    property: (property_identifier) @call.argref_method))

(object
  (shorthand_property_identifier) @call.argref)
