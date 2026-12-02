package sqlmigration

import (
	"context"

	"github.com/fuseone-io/fusescope/pkg/factory"
	"github.com/fuseone-io/fusescope/pkg/sqlschema"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
)

type addNativeArtifactCandidates struct {
	sqlschema sqlschema.SQLSchema
}

func NewAddNativeArtifactCandidatesFactory(schema sqlschema.SQLSchema) factory.ProviderFactory[SQLMigration, Config] {
	return factory.NewProviderFactory(factory.MustNewName("add_native_artifact_candidates"), func(context.Context, factory.ProviderSettings, Config) (SQLMigration, error) {
		return &addNativeArtifactCandidates{sqlschema: schema}, nil
	})
}

func (migration *addNativeArtifactCandidates) Register(migrations *migrate.Migrations) error {
	return migrations.Register(migration.Up, migration.Down)
}

func (migration *addNativeArtifactCandidates) Up(ctx context.Context, db *bun.DB) error {
	operator := migration.sqlschema.Operator()
	sqls := operator.CreateTable(&sqlschema.Table{
		Name: "native_artifact_candidate",
		Columns: []*sqlschema.Column{
			{Name: "id", DataType: sqlschema.DataTypeText},
			{Name: "org_id", DataType: sqlschema.DataTypeText},
			{Name: "kind", DataType: sqlschema.DataTypeText},
			{Name: "identity", DataType: sqlschema.DataTypeText},
			{Name: "architecture", DataType: sqlschema.DataTypeText},
			{Name: "digest", DataType: sqlschema.DataTypeText},
			{Name: "size", DataType: sqlschema.DataTypeBigInt},
			{Name: "created_at", DataType: sqlschema.DataTypeTimestamp},
		},
		PrimaryKeyConstraint: &sqlschema.PrimaryKeyConstraint{ColumnNames: []sqlschema.ColumnName{"id"}},
		ForeignKeyConstraints: []*sqlschema.ForeignKeyConstraint{
			{ReferencingColumnName: "org_id", ReferencedTableName: "organizations", ReferencedColumnName: "id"},
		},
	})
	sqls = append(sqls, operator.CreateIndex(&sqlschema.UniqueIndex{
		TableName:   "native_artifact_candidate",
		ColumnNames: []sqlschema.ColumnName{"org_id", "kind", "identity", "architecture", "digest"},
	})...)
	sqls = append(sqls, operator.CreateTable(&sqlschema.Table{
		Name: "native_artifact_upload",
		Columns: []*sqlschema.Column{
			{Name: "candidate_id", DataType: sqlschema.DataTypeText},
			{Name: "uploader", DataType: sqlschema.DataTypeText},
			{Name: "application_id", DataType: sqlschema.DataTypeText},
			{Name: "release_name", DataType: sqlschema.DataTypeText},
			{Name: "service_name", DataType: sqlschema.DataTypeText},
			{Name: "uploaded_at", DataType: sqlschema.DataTypeTimestamp},
		},
		PrimaryKeyConstraint: &sqlschema.PrimaryKeyConstraint{
			ColumnNames: []sqlschema.ColumnName{"candidate_id", "uploader", "application_id", "release_name", "service_name"},
		},
		ForeignKeyConstraints: []*sqlschema.ForeignKeyConstraint{
			{ReferencingColumnName: "candidate_id", ReferencedTableName: "native_artifact_candidate", ReferencedColumnName: "id"},
		},
	})...)

	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, statement := range sqls {
			if _, err := tx.ExecContext(ctx, string(statement)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (migration *addNativeArtifactCandidates) Down(context.Context, *bun.DB) error {
	return nil
}
