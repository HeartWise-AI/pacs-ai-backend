package entity

// Fine-grained model administration permissions (issue #820 / A3).
// Names are stored in Firestore and returned to the viewer; never rename them.
const (
	PermModelsRead         = "models.read"
	PermModelsPlan         = "models.plan"
	PermModelsApprove      = "models.approve"
	PermModelsDeploy       = "models.deploy"
	PermModelsRollback     = "models.rollback"
	PermModelsRegister     = "models.register"
	PermModelsMove         = "models.move"
	PermModelsLifecycle    = "models.lifecycle"
	PermModelsDecommission = "models.decommission"
	PermModelsPublish      = "models.publish"
	PermModelsRevoke       = "models.revoke"
)

// ModelsManageCompatPermissions are the capabilities models.manage implied
// before A3. Holders of the legacy permission keep them in compatibility mode.
// Newly sensitive privileges (plan, approve, publish, revoke) are not included.
var ModelsManageCompatPermissions = []string{
	PermModelsRead,
	PermModelsRegister,
	PermModelsDeploy,
	PermModelsRollback,
	PermModelsMove,
	PermModelsLifecycle,
	PermModelsDecommission,
}

// FineGrainedModelPermissions is the full A3 model action catalog.
var FineGrainedModelPermissions = []string{
	PermModelsRead,
	PermModelsPlan,
	PermModelsApprove,
	PermModelsDeploy,
	PermModelsRollback,
	PermModelsRegister,
	PermModelsMove,
	PermModelsLifecycle,
	PermModelsDecommission,
	PermModelsPublish,
	PermModelsRevoke,
}

// IsFineGrainedModelPermission reports whether permission is one of the A3 splits.
func IsFineGrainedModelPermission(permission string) bool {
	return contains(FineGrainedModelPermissions, permission)
}

// ModelsManageImplies reports whether the legacy models.manage permission
// satisfies the requested fine-grained action under compatibility mode.
func ModelsManageImplies(permission string) bool {
	return contains(ModelsManageCompatPermissions, permission)
}

// expandLegacyModelPermissions grants the pre-A3 models.manage capabilities
// when that legacy permission is held, without granting plan/approve/publish/revoke.
func expandLegacyModelPermissions(access *Access) {
	if access == nil || access.permissions == nil {
		return
	}
	if _, ok := access.permissions[PermModelsManage]; !ok {
		return
	}
	for _, permission := range ModelsManageCompatPermissions {
		access.permissions[permission] = struct{}{}
	}
}
