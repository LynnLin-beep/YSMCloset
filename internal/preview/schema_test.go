package preview

import (
	"bytes"
	"os"
	"testing"
)

// schemaCopyPath 是包内副本；apiPath 是冻结契约原件。
const (
	schemaCopyPath = "schema/preview-ir.schema.json"
	apiSchemaPath  = "../../api/preview-ir.schema.json"
)

// 包外文件无法 //go:embed，所以 preview 内放一份副本；本测试防止两处漂移。
func TestSchemaCopyMatchesFrozenContract(t *testing.T) {
	inPackage, err := os.ReadFile(schemaCopyPath)
	if err != nil {
		t.Fatalf("read embedded schema copy: %v", err)
	}
	contract, err := os.ReadFile(apiSchemaPath)
	if err != nil {
		t.Fatalf("read api schema: %v", err)
	}
	if !bytes.Equal(inPackage, contract) {
		t.Fatalf("schema drift: %s differs from %s (%d vs %d bytes)", schemaCopyPath, apiSchemaPath, len(inPackage), len(contract))
	}
}

// 嵌入的字节必须与磁盘副本一致（防止 //go:embed 指到别的文件）。
func TestEmbeddedSchemaIsTheCopy(t *testing.T) {
	disk, err := os.ReadFile(schemaCopyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(embeddedSchema(), disk) {
		t.Fatal("embedded schema differs from the on-disk copy")
	}
}
