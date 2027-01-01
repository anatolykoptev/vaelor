(call
  function: (identifier) @call.function)

(call
  function: (attribute
    attribute: (identifier) @call.method))

; Function references passed as arguments — heuristic. Tagged as argref so
; the call graph drops unresolved ones by default (vars, locals, attrs).
(call
  arguments: (argument_list
    (identifier) @call.argref))

; Decorator references (the decorator itself is a "call" to the function)
(decorator (identifier) @call.function)
(decorator (attribute attribute: (identifier) @call.method))
; Decorator with call syntax: @decorator(args)
(decorator (call function: (identifier) @call.function))
(decorator (call function: (attribute attribute: (identifier) @call.method)))

; super() calls
(call function: (identifier) @call.function (#eq? @call.function "super"))

; Function references in keyword arguments (target=callback).
(call
  arguments: (argument_list
    (keyword_argument
      value: (identifier) @call.argref)))

(call
  arguments: (argument_list
    (keyword_argument
      value: (attribute
        attribute: (identifier) @call.argref_method))))

; Qualified function references in positional arguments (call(mod.compute, ...)).
(call
  arguments: (argument_list
    (attribute
      attribute: (identifier) @call.argref_method)))

; Function references stored in dictionary values.
(pair
  value: (identifier) @call.argref)

(pair
  value: (attribute
    attribute: (identifier) @call.argref_method))

; Function references stored in list, tuple, and set values.
(list
  (identifier) @call.argref)

(tuple
  (identifier) @call.argref)

(set
  (identifier) @call.argref)

(list
  (attribute
    attribute: (identifier) @call.argref_method))

(tuple
  (attribute
    attribute: (identifier) @call.argref_method))

(set
  (attribute
    attribute: (identifier) @call.argref_method))

; Function references in default parameter values.
(default_parameter
  value: (identifier) @call.argref)

(default_parameter
  value: (attribute
    attribute: (identifier) @call.argref_method))

; Function references in decorator-free assignments.
(assignment
  right: (identifier) @call.argref)

(assignment
  right: (attribute
    attribute: (identifier) @call.argref_method))

; Function references returned as values.
(return_statement
  (identifier) @call.argref)

(return_statement
  (attribute
    attribute: (identifier) @call.argref_method))
