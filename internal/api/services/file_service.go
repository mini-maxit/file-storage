package services

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mini-maxit/file-storage/internal/config"
	"github.com/mini-maxit/file-storage/pkg/filestorage/entities"
)

type FileService struct {
	mu               sync.RWMutex // guards buckets, their Objects, and changes to the files behind them
	buckets          map[string]*entities.Bucket
	BucketsDirectory string
	uploadsDirectory string // unfinished uploads; outside BucketsDirectory so the startup scan never indexes them
}

func NewFileService(cfg *config.Config) *FileService {
	rootDir := cfg.RootDirectory
	buckets := make(map[string]*entities.Bucket)

	// Define the /buckets path
	bucketsDir := filepath.Join(rootDir, "buckets")

	// Check if the directory exists
	if _, err := os.Stat(bucketsDir); os.IsNotExist(err) {
		// If the directory doesn't exist, create it
		err := os.MkdirAll(bucketsDir, 0755)
		if err != nil {
			panic("failed to create /buckets directory: " + err.Error())
		}
	}

	// Leftovers here belong to uploads that a previous process never finished.
	uploadsDir := filepath.Join(rootDir, ".uploads")
	if err := os.RemoveAll(uploadsDir); err != nil {
		panic("failed to clear uploads directory: " + err.Error())
	}
	if err := os.MkdirAll(uploadsDir, 0755); err != nil {
		panic("failed to create uploads directory: " + err.Error())
	}

	// Scan the /buckets directory for folders
	files, err := os.ReadDir(bucketsDir)
	if err != nil {
		panic("failed to scan /buckets directory: " + err.Error())
	}

	for _, file := range files {
		if file.IsDir() {
			bucketName := file.Name()
			bucketPath := filepath.Join(bucketsDir, bucketName)

			// Get the objects (files), number of objects, and total size
			objects, numberOfObjects, totalSize := loadBucketObjects(bucketPath)

			// Add the bucket to the buckets map as a pointer
			buckets[bucketName] = &entities.Bucket{
				Name:            bucketName,
				CreationDate:    getFolderCreationTime(bucketPath),
				NumberOfObjects: numberOfObjects,
				Size:            totalSize,
				Objects:         objects,
			}
		}
	}

	return &FileService{
		buckets:          buckets,
		BucketsDirectory: bucketsDir,
		uploadsDirectory: uploadsDir,
	}
}

// loadBucketObjects loads all files (objects) in a bucket directory.
func loadBucketObjects(bucketPath string) (map[string]entities.Object, int, int) {
	objects := make(map[string]entities.Object)
	var totalSize int
	var numberOfObjects int

	err := filepath.Walk(bucketPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Only process files; ignore directories.
		if !info.IsDir() {
			// Calculate the relative key within the bucket.
			relativeKey, err := filepath.Rel(bucketPath, path)
			if err != nil {
				return err
			}

			// Determine the file type (based on extension).
			fileType := filepath.Ext(path)

			// Create an Object and add it to the map.
			objects[relativeKey] = entities.Object{
				Key:          relativeKey,
				Size:         int(info.Size()),
				LastModified: info.ModTime(),
				Type:         fileType,
			}

			// Update totals.
			numberOfObjects++
			totalSize += int(info.Size())
		}
		return nil
	})

	if err != nil {
		panic("failed to load objects for bucket " + bucketPath + ": " + err.Error())
	}

	return objects, numberOfObjects, totalSize
}

// GetBucket returns a copy of the bucket's metadata, without the objects.
func (fs *FileService) GetBucket(bucketName string) (*entities.Bucket, error) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	bucket, ok := fs.buckets[bucketName]
	if !ok {
		return nil, errors.New("bucket not found")
	}
	return bucketMetadata(bucket), nil
}

// ListObjects returns the bucket's objects whose keys start with prefix.
func (fs *FileService) ListObjects(bucketName, prefix string) ([]entities.Object, error) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	bucket, ok := fs.buckets[bucketName]
	if !ok {
		return nil, errors.New("bucket not found")
	}
	var objects []entities.Object
	for key, obj := range bucket.Objects {
		if strings.HasPrefix(key, prefix) {
			objects = append(objects, obj)
		}
	}
	return objects, nil
}

func bucketMetadata(bucket *entities.Bucket) *entities.Bucket {
	return &entities.Bucket{
		Name:            bucket.Name,
		CreationDate:    bucket.CreationDate,
		NumberOfObjects: bucket.NumberOfObjects,
		Size:            bucket.Size,
	}
}

// CreateBucket creates a new bucket.
func (fs *FileService) CreateBucket(bucket entities.Bucket) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	if _, exists := fs.buckets[bucket.Name]; exists {
		return errors.New("bucket already exists")
	}

	// Create the bucket directory in the filesystem.
	bucketPath := filepath.Join(fs.BucketsDirectory, bucket.Name)
	err := os.MkdirAll(bucketPath, 0755)
	if err != nil {
		return errors.New("failed to create bucket directory: " + err.Error())
	}

	// Ensure the Objects map is initialized.
	if bucket.Objects == nil {
		bucket.Objects = make(map[string]entities.Object)
	}

	// Add the bucket pointer to the in-memory map.
	fs.buckets[bucket.Name] = &bucket
	return nil
}

// GetAllBucketsMetadata retrieves all buckets' metadata (without the objects).
func (fs *FileService) GetAllBucketsMetadata() []*entities.Bucket {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	bucketList := make([]*entities.Bucket, 0, len(fs.buckets))
	for _, bucket := range fs.buckets {
		bucketList = append(bucketList, bucketMetadata(bucket))
	}
	return bucketList
}

// DeleteBucket deletes an empty bucket.
func (fs *FileService) DeleteBucket(bucketName string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	// Checked under the lock: an upload may have finished since the caller looked.
	if bucket, ok := fs.buckets[bucketName]; ok && len(bucket.Objects) > 0 {
		return errors.New("bucket is not empty")
	}

	// Delete the bucket directory from the file system.
	bucketPath := filepath.Join(fs.BucketsDirectory, bucketName)
	if err := os.RemoveAll(bucketPath); err != nil {
		return errors.New("failed to delete bucket directory: " + err.Error())
	}

	// Delete the bucket from the in-memory map.
	delete(fs.buckets, bucketName)
	return nil
}

// AddOrUpdateObject adds or updates (if exists) an object in a bucket. The upload is written to a temporary file
// first, so readers see the old or the new content and a failed upload leaves the old object in place.
func (fs *FileService) AddOrUpdateObject(bucketName string, objectKey string, file io.Reader) error {
	tempPath, err := fs.writeUpload(file)
	if err != nil {
		return err
	}
	defer os.Remove(tempPath) // a no-op once the file is renamed

	fs.mu.Lock()
	defer fs.mu.Unlock()

	bucket, ok := fs.buckets[bucketName]
	if !ok {
		return errors.New("bucket not found")
	}

	// Create the directory for the object if it doesn't exist.
	objectPath := filepath.Join(fs.BucketsDirectory, bucketName, objectKey)
	if err := os.MkdirAll(filepath.Dir(objectPath), 0755); err != nil {
		return errors.New("failed to create object directory: " + err.Error())
	}
	if err := os.Rename(tempPath, objectPath); err != nil {
		return errors.New("failed to store object file: " + err.Error())
	}

	// Get file info.
	fileInfo, err := os.Stat(objectPath)
	if err != nil {
		return errors.New("failed to stat object file: " + err.Error())
	}

	size := fileInfo.Size()
	lastModified := fileInfo.ModTime()

	// If the object already exists, adjust the bucket size.
	if existingObject, exists := bucket.Objects[objectKey]; exists {
		bucket.Size -= existingObject.Size
	}

	// Add or update the object in the map.
	bucket.Objects[objectKey] = entities.Object{
		Key:          objectKey,
		Size:         int(size),
		LastModified: lastModified,
		Type:         filepath.Ext(objectKey),
	}

	// Update bucket metadata.
	bucket.NumberOfObjects = len(bucket.Objects)
	bucket.Size += int(size)

	return nil
}

// writeUpload copies file to a temporary file on the same volume as the buckets and returns its path.
func (fs *FileService) writeUpload(file io.Reader) (string, error) {
	tempFile, err := os.CreateTemp(fs.uploadsDirectory, "upload-*")
	if err != nil {
		return "", errors.New("failed to create temporary file: " + err.Error())
	}
	_, err = io.Copy(tempFile, file)
	err = errors.Join(err, tempFile.Chmod(0644), tempFile.Close())
	if err != nil {
		_ = os.Remove(tempFile.Name())
		return "", errors.New("failed to write object file: " + err.Error())
	}
	return tempFile.Name(), nil
}

// GetObject retrieves the object's metadata from the in-memory map.
func (fs *FileService) GetObject(bucketName, objectKey string) (*entities.Object, error) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()

	bucket, ok := fs.buckets[bucketName]
	if !ok {
		return nil, errors.New("bucket not found")
	}

	obj, exists := bucket.Objects[objectKey]
	if !exists {
		return nil, errors.New("object not found")
	}

	// Return the address of the object copy.
	return &obj, nil
}

// GetObjectFilePath returns the absolute path of the object file on disk.
func (fs *FileService) GetObjectFilePath(bucketName, objectKey string) (string, error) {
	// Build the path.
	objectPath := filepath.Join(fs.BucketsDirectory, bucketName, objectKey)

	// Check if file exists.
	info, err := os.Stat(objectPath)
	if os.IsNotExist(err) || info.IsDir() {
		return "", errors.New("object file not found or is a directory")
	} else if err != nil {
		return "", err
	}

	return objectPath, nil
}

// RemoveObject deletes an object file from disk and updates in-memory metadata.
func (fs *FileService) RemoveObject(bucketName, objectKey string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	bucket, ok := fs.buckets[bucketName]
	if !ok {
		return errors.New("bucket not found")
	}

	obj, exists := bucket.Objects[objectKey]
	if !exists {
		return errors.New("object not found")
	}

	// Construct the file path on disk.
	objectPath := filepath.Join(fs.BucketsDirectory, bucketName, objectKey)
	if err := os.Remove(objectPath); err != nil && !os.IsNotExist(err) {
		return err
	}

	// Update bucket metadata.
	bucket.Size -= obj.Size
	delete(bucket.Objects, objectKey)
	bucket.NumberOfObjects = len(bucket.Objects)
	return nil
}

// RemoveObjects deletes all objects in the specified bucket whose keys start with the given prefix.
func (fs *FileService) RemoveObjects(bucketName, prefix string) ([]entities.Object, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	bucket, ok := fs.buckets[bucketName]
	if !ok {
		return nil, errors.New("bucket not found")
	}

	var removedObjects []entities.Object

	// Iterate over a copy of the keys to avoid modifying the map during iteration.
	for key, obj := range bucket.Objects {
		if strings.HasPrefix(key, prefix) {
			// Construct the absolute path of the object file.
			objectPath := filepath.Join(fs.BucketsDirectory, bucketName, key)

			// Remove the file from disk.
			if err := os.Remove(objectPath); err != nil && !os.IsNotExist(err) {
				return nil, errors.New("failed to remove object " + key + ": " + err.Error())
			}

			// Append the object to the list of removed objects.
			removedObjects = append(removedObjects, obj)

			// Update bucket metadata.
			bucket.Size -= obj.Size
			delete(bucket.Objects, key)
		}
	}

	// Update the number of objects in the bucket.
	bucket.NumberOfObjects = len(bucket.Objects)

	return removedObjects, nil
}

// getFolderCreationTime retrieves the creation time of a folder (approximation using mod time).
func getFolderCreationTime(folderPath string) time.Time {
	info, err := os.Stat(folderPath)
	if err != nil {
		return time.Now()
	}
	return info.ModTime()
}
