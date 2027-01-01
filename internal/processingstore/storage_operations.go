package processingstore

const StorageOperationKindPlace = "place"

const StorageOperationKindEvacuate = "evacuate"

const StorageOperationKindPhotoImport = "photo_import"

var StorageOperationKinds = []string{
	StorageOperationKindPlace, StorageOperationKindEvacuate, "repair", "salvage", StorageOperationKindPhotoImport, StorageOperationKindPhotoCheckout, StorageOperationKindPhotoCheckoutCommit, StorageOperationKindPhotoCheckoutScan, StorageOperationKindPhotoCheckoutRebind,
}
