// The object listing and multi-object removal of the S3 fake
// (log_file_controller_test.go), for the upload reaper's tests: ListObjectsV2
// pages in key order with each object's write time, and a multi-object delete
// that removes the named keys and answers each as deleted, as S3 does for a key
// that held no object too. All names and keys are synthetic.
package controller

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// One object the fake lists.
type fakeMinioObject struct {
	size         int64
	lastModified time.Time
}

// One multi-object delete the fake answered.
type fakeMinioRemove struct {
	bucket string
	keys   []string
}

// Places an object written at lastModified.
func (self *fakeMinio) PutObjectAt(bucket string, key string, lastModified time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.objects == nil {
		self.objects = map[string]map[string]fakeMinioObject{}
	}
	if self.objects[bucket] == nil {
		self.objects[bucket] = map[string]fakeMinioObject{}
	}
	self.objects[bucket][key] = fakeMinioObject{size: 1, lastModified: lastModified.UTC()}
}

// The bucket's keys, in order.
func (self *fakeMinio) ObjectKeys(bucket string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	keys := []string{}
	for key := range self.objects[bucket] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// The multi-object deletes the fake answered, oldest first.
func (self *fakeMinio) Removes() []fakeMinioRemove {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.removes)
}

// The XML text of value.
func fakeMinioXmlText(value string) string {
	var escaped bytes.Buffer
	_ = xml.EscapeText(&escaped, []byte(value))
	return escaped.String()
}

// Answers ListObjectsV2: the keys under prefix after start-after and the
// continuation token (the last key of the page before), at most max-keys.
func (self *fakeMinio) serveListObjects(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	bucket := strings.Trim(r.URL.Path, "/")
	prefix := query.Get("prefix")
	after := query.Get("start-after")
	if token := query.Get("continuation-token"); after < token {
		after = token
	}
	maxKeys := 1000
	if value, err := strconv.Atoi(query.Get("max-keys")); err == nil && 0 < value && value < maxKeys {
		maxKeys = value
	}
	self.stateLock.Lock()
	keys := []string{}
	for key := range self.objects[bucket] {
		if strings.HasPrefix(key, prefix) && after < key {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	truncated := maxKeys < len(keys)
	if truncated {
		keys = keys[:maxKeys]
	}
	var body strings.Builder
	body.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	body.WriteString(`<Name>` + fakeMinioXmlText(bucket) + `</Name><Prefix>` + fakeMinioXmlText(prefix) + `</Prefix>`)
	body.WriteString(`<KeyCount>` + strconv.Itoa(len(keys)) + `</KeyCount><MaxKeys>` + strconv.Itoa(maxKeys) + `</MaxKeys>`)
	body.WriteString(`<IsTruncated>` + strconv.FormatBool(truncated) + `</IsTruncated>`)
	if truncated {
		body.WriteString(`<NextContinuationToken>` + fakeMinioXmlText(keys[len(keys)-1]) + `</NextContinuationToken>`)
	}
	for _, key := range keys {
		object := self.objects[bucket][key]
		body.WriteString(`<Contents><Key>` + fakeMinioXmlText(key) + `</Key>`)
		body.WriteString(`<LastModified>` + object.lastModified.Format("2006-01-02T15:04:05.000Z") + `</LastModified>`)
		body.WriteString(`<Size>` + strconv.FormatInt(object.size, 10) + `</Size><ETag>"synthetic"</ETag></Contents>`)
	}
	body.WriteString(`</ListBucketResult>`)
	self.stateLock.Unlock()
	writeFakeMinioXml(w, http.StatusOK, body.String())
}

// Answers a multi-object delete: removes each named key and reports it
// deleted.
func (self *fakeMinio) serveRemoveObjects(w http.ResponseWriter, r *http.Request) {
	bucket := strings.Trim(r.URL.Path, "/")
	body, err := io.ReadAll(r.Body)
	var request struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err == nil {
		err = xml.Unmarshal(body, &request)
	}
	if err != nil {
		writeFakeMinioXml(w, http.StatusBadRequest, `<Error><Code>MalformedXML</Code><Message>bad delete</Message></Error>`)
		return
	}
	remove := fakeMinioRemove{bucket: bucket}
	var response strings.Builder
	response.WriteString(`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	self.stateLock.Lock()
	for _, object := range request.Objects {
		delete(self.objects[bucket], object.Key)
		remove.keys = append(remove.keys, object.Key)
		response.WriteString(`<Deleted><Key>` + fakeMinioXmlText(object.Key) + `</Key></Deleted>`)
	}
	self.removes = append(self.removes, remove)
	self.stateLock.Unlock()
	response.WriteString(`</DeleteResult>`)
	writeFakeMinioXml(w, http.StatusOK, response.String())
}
