package data

import "github.com/aiviarium/magpie/data"

// data.Info describes the collection.
func (c *Collection) Info() data.Info {
	in := data.Info{Log: c.Def.IsLog(), Collection: data.Ref{Namespace: c.App, Name: c.Def.Name}, Scope: c.Def.ScopeOf(), Trash: c.Def.Trash && !c.Def.IsLog(), AdminOnly: c.Def.AccessOf().Admin,
		Fields: []data.FieldInfo{}, SearchFields: []string{}}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		fi := data.FieldInfo{Name: f.Name, Type: f.Type, Required: f.Required, Values: []string{}}
		if f.Type == "ref" || f.Type == "refs" {
			fi.RefTo = f.To
		}
		if f.Type == "enum" {
			fi.Values = append(fi.Values, f.EnumValues()...)
		}
		in.Fields = append(in.Fields, fi)
		if f.Search {
			in.SearchFields = append(in.SearchFields, f.Name)
		}
	}
	return in
}
