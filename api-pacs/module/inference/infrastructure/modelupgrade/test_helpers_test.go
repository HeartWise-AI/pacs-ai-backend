package modelupgrade

// waitForPublications blocks until every queued publication was attempted.
func (manager *OperationManager) waitForPublications() {
	manager.pendingPublications.Wait()
}
