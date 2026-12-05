package data

// FieldInfo is a field as callers see it.
type FieldInfo struct {
	Name, Type string
	Required   bool
	RefTo      string
	Values     []string // an enum's
}

// Info is a collection as callers see it.
type Info struct {
	Log          bool
	Scope        Scope
	Fields       []FieldInfo
	Trash        bool
	SearchFields []string
	AdminOnly    bool
}

// Info describes the collection.
func (c *Collection) Info() Info {
	in := Info{Log: c.Def.IsLog(), Scope: c.Def.scope(), Trash: c.Def.Trash && !c.Def.IsLog(), AdminOnly: c.Def.access().Admin,
		Fields: []FieldInfo{}, SearchFields: []string{}}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		fi := FieldInfo{Name: f.Name, Type: f.Type, Required: f.Required, Values: []string{}}
		if f.Type == "ref" || f.Type == "refs" {
			fi.RefTo = f.To
		}
		if f.Type == "enum" {
			fi.Values = append(fi.Values, f.enum...)
		}
		in.Fields = append(in.Fields, fi)
		if f.Search {
			in.SearchFields = append(in.SearchFields, f.Name)
		}
	}
	return in
}
