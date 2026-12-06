package repo

import (
	"fmt"

	"github.com/odvcencio/graft/pkg/entity"
)

func parseStoredEntityKind(s string) (entity.EntityKind, bool) {
	switch s {
	case "preamble":
		return entity.KindPreamble, true
	case "import_block":
		return entity.KindImportBlock, true
	case "declaration":
		return entity.KindDeclaration, true
	case "interstitial":
		return entity.KindInterstitial, true
	default:
		return 0, false
	}
}

// ReadPersistedEntityList reconstructs an entity.EntityList directly from
// stored v2 EntityListObj + EntityObj chunks without invoking tree-sitter.
// Returns (nil, false, nil) when entry has no EntityListHash or when stored
// entities belong to a legacy v1 commit lacking persisted IdentityKey metadata.
func (r *Repo) ReadPersistedEntityList(entry TreeFileEntry) (*entity.EntityList, bool, error) {
	if entry.EntityListHash == "" {
		return nil, false, nil
	}
	elObj, err := r.Store.ReadEntityList(entry.EntityListHash)
	if err != nil {
		return nil, false, fmt.Errorf("read entity list %s (%s): %w", entry.EntityListHash, entry.Path, err)
	}
	if len(elObj.EntityRefs) == 0 {
		return nil, false, nil
	}

	entities := make([]entity.Entity, 0, len(elObj.EntityRefs))
	var cursor uint32
	totalBytes := 0
	for _, ref := range elObj.EntityRefs {
		entObj, err := r.Store.ReadEntity(ref)
		if err != nil {
			return nil, false, fmt.Errorf("read entity %s (%s): %w", ref, entry.Path, err)
		}
		if entObj.IdentityKey == "" && !entObj.HasOrdinal {
			// Legacy v1 entity object without full chunk identity metadata;
			// caller should fall back to blob extraction.
			return nil, false, nil
		}
		kind, ok := parseStoredEntityKind(entObj.Kind)
		if !ok {
			return nil, false, nil
		}
		startByte := cursor
		endByte := cursor + uint32(len(entObj.Body))
		cursor = endByte
		totalBytes += len(entObj.Body)

		ent := entity.Entity{
			Kind:          kind,
			Name:          entObj.Name,
			DeclKind:      entObj.DeclKind,
			Receiver:      entObj.Receiver,
			Signature:     entObj.Signature,
			Ordinal:       entObj.Ordinal,
			ParentKey:     entObj.ParentKey,
			SubChunkKind:  entObj.SubChunkKind,
			SubChunkLabel: entObj.SubChunkLabel,
			Body:          entObj.Body,
			BodyHash:      string(entObj.BodyHash),
			SignatureHash: entObj.SignatureHash,
			SkeletonHash:  entObj.SkeletonHash,
			StartByte:     startByte,
			EndByte:       endByte,
			StartLine:     entObj.StartLine,
			EndLine:       entObj.EndLine,
			PrevEntityKey: entObj.PrevEntityKey,
			NextEntityKey: entObj.NextEntityKey,
		}
		if ent.BodyHash == "" || (kind == entity.KindDeclaration && ent.SkeletonHash == "") {
			ent.ComputeHash()
		}
		entities = append(entities, ent)
	}

	src := make([]byte, 0, totalBytes)
	for i := range entities {
		src = append(src, entities[i].Body...)
	}

	diags := make([]entity.ExtractionDiagnostic, 0, len(elObj.Diagnostics))
	for _, d := range elObj.Diagnostics {
		diags = append(diags, entity.ExtractionDiagnostic{
			Severity: d.Severity,
			Code:     d.Code,
			Message:  d.Message,
		})
	}

	return &entity.EntityList{
		Language:        elObj.Language,
		Path:            entry.Path,
		Source:          src,
		Entities:        entities,
		Diagnostics:     diags,
		HasSyntaxErrors: elObj.HasSyntaxErrors,
	}, true, nil
}

// ReadOrExtractEntityList loads a persisted v2 EntityList when available, or
// falls back to reading entry.BlobHash and extracting via gotreesitter.
func (r *Repo) ReadOrExtractEntityList(entry TreeFileEntry) (*entity.EntityList, []byte, error) {
	if el, ok, err := r.ReadPersistedEntityList(entry); err != nil {
		return nil, nil, err
	} else if ok {
		return el, el.Source, nil
	}

	blob, err := r.Store.ReadBlob(entry.BlobHash)
	if err != nil {
		return nil, nil, fmt.Errorf("read blob %s (%s): %w", entry.BlobHash, entry.Path, err)
	}
	el, err := entity.Extract(entry.Path, blob.Data)
	if err != nil {
		return nil, blob.Data, err
	}
	return el, blob.Data, nil
}
