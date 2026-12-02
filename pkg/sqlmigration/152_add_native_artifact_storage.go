package sqlmigration

import (
	"context"

	"github.com/fuseone-io/fusescope/pkg/factory"
	"github.com/fuseone-io/fusescope/pkg/sqlschema"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
)

type addNativeArtifactStorage struct {
	sqlschema sqlschema.SQLSchema
}

func NewAddNativeArtifactStorageFactory(schema sqlschema.SQLSchema) factory.ProviderFactory[SQLMigration, Config] {
	return factory.NewProviderFactory(factory.MustNewName("add_native_artifact_storage"), func(context.Context, factory.ProviderSettings, Config) (SQLMigration, error) {
		return &addNativeArtifactStorage{sqlschema: schema}, nil
	})
}

func (migration *addNativeArtifactStorage) Register(migrations *migrate.Migrations) error {
	return migrations.Register(migration.Up, migration.Down)
}

func (migration *addNativeArtifactStorage) Up(ctx context.Context, db *bun.DB) error {
	operator := migration.sqlschema.Operator()
	sqls := operator.CreateTable(&sqlschema.Table{
		Name: "native_artifact_lock",
		Columns: []*sqlschema.Column{
			{Name: "org_id", DataType: sqlschema.DataTypeText},
		},
		PrimaryKeyConstraint: &sqlschema.PrimaryKeyConstraint{ColumnNames: []sqlschema.ColumnName{"org_id"}},
		ForeignKeyConstraints: []*sqlschema.ForeignKeyConstraint{
			{ReferencingColumnName: "org_id", ReferencedTableName: "organizations", ReferencedColumnName: "id"},
		},
	})
	sqls = append(sqls, operator.CreateTable(&sqlschema.Table{
		Name: "native_artifact_blob",
		Columns: []*sqlschema.Column{
			{Name: "id", DataType: sqlschema.DataTypeText},
			{Name: "org_id", DataType: sqlschema.DataTypeText},
			{Name: "candidate_id", DataType: sqlschema.DataTypeText, Nullable: true},
			{Name: "version", DataType: sqlschema.DataTypeBigInt},
			{Name: "digest", DataType: sqlschema.DataTypeText},
			{Name: "size", DataType: sqlschema.DataTypeBigInt},
			{Name: "detached_at", DataType: sqlschema.DataTypeTimestamp, Nullable: true},
		},
		PrimaryKeyConstraint: &sqlschema.PrimaryKeyConstraint{ColumnNames: []sqlschema.ColumnName{"id"}},
		ForeignKeyConstraints: []*sqlschema.ForeignKeyConstraint{
			{ReferencingColumnName: "org_id", ReferencedTableName: "organizations", ReferencedColumnName: "id"},
			{ReferencingColumnName: "candidate_id", ReferencedTableName: "native_artifact_candidate", ReferencedColumnName: "id"},
		},
	})...)
	sqls = append(sqls, operator.CreateIndex(&sqlschema.UniqueIndex{
		TableName:   "native_artifact_blob",
		ColumnNames: []sqlschema.ColumnName{"candidate_id", "version"},
	})...)
	sqls = append(sqls, createIndexSQL("native_artifact_blob", []sqlschema.ColumnName{"org_id", "detached_at"}))

	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, statement := range sqls {
			if _, err := tx.ExecContext(ctx, string(statement)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (migration *addNativeArtifactStorage) Down(context.Context, *bun.DB) error {
	return nil
}
