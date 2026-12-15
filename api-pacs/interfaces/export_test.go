package interfaces

// UseEmptyServiceContainerForTests lets router tests call InitRouter without
// opening Redis, Postgres, or the other process dependencies.
func UseEmptyServiceContainerForTests() {
	k = &kernel{}
}
