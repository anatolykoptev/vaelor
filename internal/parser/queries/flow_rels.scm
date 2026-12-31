; Type relationships for Flow-annotated JavaScript.

(class_declaration
  name: (identifier) @rel.subject
  (class_heritage
    (identifier) @rel.target))

(class_declaration
  name: (identifier) @rel.subject
  implements: (class_implements
    id: (identifier) @rel.impl_target))

(interface_declaration
  id: (identifier) @rel.subject
  extends: (interface_extends
    id: (identifier) @rel.target))
