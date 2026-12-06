#!/usr/bin/env python3
"""Generates <file>_gen.go: marker methods and encoding/json methods for
the types declared in a machinemodel source file. usage: gen.py states.go ..."""
import re, sys, os
for path in sys.argv[1:]:
    src = open(path).read()
    out = ["// Code generated from %s by gen.py (see states.go header); DO NOT EDIT.\n\npackage machinemodel\n" % os.path.basename(path)]
    variants = set()
    for m in re.finditer(r'registerEnum\[(\w+)\]\((.*?)\n\)', src, re.S):
        iface, body = m.group(1), m.group(2)
        out.append("\n// %s variants\n" % iface)
        for vm in re.finditer(r'v(?:EmptyStruct)?\("\w+", (\w+)\{\}\)', body):
            t = vm.group(1)
            out.append("func (%s) is%s() {}\n" % (t, iface))
            out.append("func (x %s) MarshalJSON() ([]byte, error) { return Marshal(x) }\n" % t)
            variants.add(t)
        out.append("\n// Decode%s decodes one %s the way Core's serde does.\n" % (iface, iface))
        out.append("func Decode%s(data []byte) (%s, error) {\n\tvar x %s\n\terr := Unmarshal(data, &x)\n\treturn x, err\n}\n" % (iface, iface, iface))
    for m in re.finditer(r'^type (\w+) string$', src, re.M):
        t = m.group(1)
        out.append("\nfunc (x %s) MarshalJSON() ([]byte, error) { return Marshal(x) }\nfunc (x *%s) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }\n" % (t, t))
    for m in re.finditer(r'^type (\w+) struct \{$(.*?)^\}', src, re.M | re.S):
        t = m.group(1)
        if 'serde:"' not in m.group(2): continue
        if t in ('UnportedError',) or t in variants: continue
        out.append("\nfunc (x %s) MarshalJSON() ([]byte, error) { return Marshal(x) }\nfunc (x *%s) UnmarshalJSON(b []byte) error { return Unmarshal(b, x) }\n" % (t, t))
    open(path[:-3] + "_gen.go", "w").write("".join(out))
