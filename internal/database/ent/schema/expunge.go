package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type Expunge struct {
	ent.Schema
}

func (Expunge) Fields() []ent.Field {
	return []ent.Field{
		ulidField(),
		field.String("container"),
		field.Uint32("uid"),
		field.Int64("mod_seq"),
		createdAtField(),
	}
}

func (Expunge) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("container", "uid").Unique(),
		index.Fields("container", "mod_seq"),
		index.Fields("created_at"),
	}
}
