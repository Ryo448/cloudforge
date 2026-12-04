package snapshots

import (
	"cloudforge/core/internal/databases"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"time"
)

const (
	ProviderGoogleDrive  = "google_drive"
	ProviderCloudflareR2 = "cloudflare_r2"
)

func NormalizeProvider(provider string) (string, error) {
	switch provider {
	case "", ProviderGoogleDrive:
		return ProviderGoogleDrive, nil
	case ProviderCloudflareR2:
		return ProviderCloudflareR2, nil
	default:
		return "", errors.New("provedor de backup inválido")
	}
}

func providerDisplayName(provider string) string {
	switch provider {
	case ProviderCloudflareR2:
		return "Cloudflare R2"
	default:
		return "Google Drive"
	}
}

type remoteFolder struct {
	ID           string
	Name         string
	ParentID     string
	Installation string
	DatabaseID   string
	Engine       string
	Machine      string
}

type remoteObject struct {
	Provider string
	ID       string
	Name     string
	FolderID string
	Created  time.Time
	Size     int64
	MD5      string
	SHA256   string
	Props    map[string]string
}

type storageProvider interface {
	ID() string
	DisplayName() string
	Ready() (scopeID string, err error)
	ConfiguredScope() string
	EnsureFolder(ctx context.Context, scopeID string, db databases.Instance, create bool) (remoteFolder, error)
	Upload(ctx context.Context, scopeID string, folder remoteFolder, name string, file *os.File, sum digest, props map[string]string, progress func(int)) (remoteObject, error)
	ListFolder(ctx context.Context, scopeID string, folder remoteFolder) ([]remoteObject, error)
	GetObject(ctx context.Context, scopeID string, remoteID, engine string) (remoteObject, error)
	Download(ctx context.Context, scopeID string, obj remoteObject, out io.Writer, progress func(int)) error
	Delete(ctx context.Context, scopeID string, folder remoteFolder, remoteID string) error
	ListRecoverable(ctx context.Context, scopeID string, currentInstallation, currentDatabaseID, engine string) ([]Snapshot, error)
}

func objectToSnapshot(obj remoteObject, folderID, machine string) Snapshot {
	if folderID == "" {
		folderID = obj.FolderID
	}
	return Snapshot{
		ID:               obj.Props["snapshot"],
		Provider:         obj.Provider,
		RemoteID:         obj.ID,
		DriveID:          obj.ID,
		DatabaseID:       obj.Props["database"],
		Engine:           obj.Props["engine"],
		Created:          obj.Created,
		Mode:             obj.Props["mode"],
		Size:             obj.Size,
		Name:             obj.Name,
		Format:           obj.Props["format"],
		Version:          obj.Props["version"],
		PostgresDatabase: obj.Props["postgresDatabase"],
		Folder:           folderID,
		Installation:     obj.Props["installation"],
		Machine:          machine,
		Checksum:         obj.Props["sha256"],
	}
}

type driveProvider struct {
	service *Service
}

func (p driveProvider) ID() string          { return ProviderGoogleDrive }
func (p driveProvider) DisplayName() string { return "Google Drive" }

func (p driveProvider) Ready() (string, error) {
	return p.service.connected()
}

func (p driveProvider) ConfiguredScope() string {
	state := p.service.drive.status()
	if state.Account != nil {
		return state.Account.ID
	}
	return ""
}

func driveFolderFromRemote(folder remoteFolder) driveFile {
	var parents []string
	if folder.ParentID != "" {
		parents = []string{folder.ParentID}
	}
	return driveFile{
		ID:      folder.ID,
		Name:    folder.Name,
		MIME:    folderMIME,
		Parents: parents,
		Props: map[string]string{
			"cfKind":       "database",
			"installation": folder.Installation,
			"database":     folder.DatabaseID,
			"engine":       folder.Engine,
		},
	}
}

func driveObjectToRemote(item driveFile, folderID string) remoteObject {
	if folderID == "" && len(item.Parents) == 1 {
		folderID = item.Parents[0]
	}
	return remoteObject{
		Provider: ProviderGoogleDrive,
		ID:       item.ID,
		Name:     item.Name,
		FolderID: folderID,
		Created:  item.Created,
		Size:     item.Size,
		MD5:      item.MD5,
		SHA256:   item.SHA256,
		Props:    maps.Clone(item.Props),
	}
}

func remoteObjectToDrive(obj remoteObject) driveFile {
	var parents []string
	if obj.FolderID != "" {
		parents = []string{obj.FolderID}
	}
	return driveFile{
		ID:      obj.ID,
		Name:    obj.Name,
		Parents: parents,
		Created: obj.Created,
		Size:    obj.Size,
		MD5:     obj.MD5,
		SHA256:  obj.SHA256,
		Props:   maps.Clone(obj.Props),
	}
}

func (p driveProvider) EnsureFolder(ctx context.Context, scopeID string, db databases.Instance, create bool) (remoteFolder, error) {
	folder, err := p.service.folder(ctx, scopeID, db, create)
	if err != nil || folder.ID == "" {
		return remoteFolder{}, err
	}
	parentID := ""
	if len(folder.Parents) == 1 {
		parentID = folder.Parents[0]
	}
	return remoteFolder{
		ID:           folder.ID,
		Name:         folder.Name,
		ParentID:     parentID,
		Installation: folder.Props["installation"],
		DatabaseID:   folder.Props["database"],
		Engine:       folder.Props["engine"],
	}, nil
}

func (p driveProvider) Upload(ctx context.Context, scopeID string, folder remoteFolder, name string, file *os.File, sum digest, props map[string]string, progress func(int)) (remoteObject, error) {
	meta := map[string]any{
		"name":          name,
		"mimeType":      "application/octet-stream",
		"parents":       []string{folder.ID},
		"appProperties": props,
	}
	item, err := p.service.drive.upload(ctx, scopeID, file, sum.Size, meta, progress)
	if err != nil && (errors.Is(err, errUploadInterrupted) || errors.Is(err, errDriveNetwork)) {
		found, lookupErr := p.service.drive.list(ctx, scopeID, qvalue(folder.ID)+" in parents and "+property("snapshot", props["snapshot"]))
		if lookupErr == nil && len(found) == 1 {
			item, err = found[0], nil
		}
	}
	if err != nil {
		return remoteObject{}, err
	}
	driveFolder := driveFolderFromRemote(folder)
	if _, valid := fileSnapshot(item, driveFolder, ""); !valid || item.Size != sum.Size || item.MD5 != sum.MD5 ||
		item.Props["sha256"] != sum.SHA256 || item.Props["snapshot"] != props["snapshot"] {
		return remoteObject{}, errors.New("o Drive não confirmou a integridade do novo snapshot")
	}
	return driveObjectToRemote(item, folder.ID), nil
}

func (p driveProvider) ListFolder(ctx context.Context, scopeID string, folder remoteFolder) ([]remoteObject, error) {
	items, err := p.service.listFolder(ctx, scopeID, driveFolderFromRemote(folder))
	if err != nil {
		return nil, err
	}
	result := make([]remoteObject, 0, len(items))
	for _, item := range items {
		result = append(result, driveObjectToRemote(item, folder.ID))
	}
	return result, nil
}

func (p driveProvider) GetObject(ctx context.Context, scopeID string, remoteID, engine string) (remoteObject, error) {
	item, err := p.service.remoteItem(ctx, scopeID, remoteID, engine)
	if err != nil {
		return remoteObject{}, err
	}
	return driveObjectToRemote(item, ""), nil
}

func (p driveProvider) Download(ctx context.Context, scopeID string, obj remoteObject, out io.Writer, progress func(int)) error {
	return p.service.drive.download(ctx, scopeID, remoteObjectToDrive(obj), out, progress)
}

func (p driveProvider) Delete(ctx context.Context, scopeID string, folder remoteFolder, remoteID string) error {
	item, exists, err := p.service.drive.get(ctx, scopeID, remoteID)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if folder.ID != "" {
		if _, valid := fileSnapshot(item, driveFolderFromRemote(folder), ""); !valid {
			return errors.New("o snapshot não pertence à pasta de origem esperada")
		}
	}
	return p.service.drive.delete(ctx, scopeID, item.ID)
}

func (p driveProvider) ListRecoverable(ctx context.Context, scopeID string, currentInstallation, currentDatabaseID, engine string) ([]Snapshot, error) {
	folders, err := p.service.drive.list(ctx, scopeID, "mimeType = "+qvalue(folderMIME)+" and "+property("cfKind", "database")+" and "+property("engine", engine))
	if err != nil {
		return nil, err
	}
	machines, err := p.service.drive.list(ctx, scopeID, "mimeType = "+qvalue(folderMIME)+" and "+property("cfKind", "machine"))
	if err != nil {
		return nil, err
	}
	roots := make(map[string]driveFile, len(machines))
	for _, root := range machines {
		if taggedFolder(root, "machine") {
			roots[root.ID] = root
		}
	}
	result := []Snapshot{}
	for _, folder := range folders {
		if len(folder.Parents) != 1 || !taggedFolder(folder, "database") || folder.Props["engine"] != engine {
			continue
		}
		root, ok := roots[folder.Parents[0]]
		if !ok || root.Props["installation"] != folder.Props["installation"] ||
			(folder.Props["installation"] == currentInstallation && folder.Props["database"] == currentDatabaseID) {
			continue
		}
		items, err := p.service.listFolder(ctx, scopeID, folder)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if row, valid := fileSnapshot(item, folder, root.Name); valid {
				row.Provider = ProviderGoogleDrive
				row.RemoteID = row.DriveID
				result = append(result, row)
			}
		}
	}
	slices.SortFunc(result, func(a, b Snapshot) int { return b.Created.Compare(a.Created) })
	return result, nil
}
