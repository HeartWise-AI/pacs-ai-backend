package entity

// TenantAccessSettings are workspace-wide access switches set by OWNER or
// ADMIN. They widen what every USER account holds, on top of the baseline
// and any custom role.
type TenantAccessSettings struct {
	// UsersCanUpload gives every USER studies.upload: they may upload their
	// own exams, which stay private to them and expire like any upload.
	// On by default (a workspace that never set it).
	UsersCanUpload bool
}

// DefaultTenantAccessSettings applies to a workspace that never set them.
func DefaultTenantAccessSettings() TenantAccessSettings {
	return TenantAccessSettings{UsersCanUpload: true}
}

// Grant adds a permission to the access (no effect on an unknown one).
func (access *Access) Grant(permission string) {
	if access.permissions == nil {
		access.permissions = map[string]struct{}{}
	}
	if IsGrantablePermission(permission) {
		access.permissions[permission] = struct{}{}
		if permission == PermModelsManage {
			expandLegacyModelPermissions(access)
		}
	}
}
