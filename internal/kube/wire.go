package kube

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// protoItem is a typed API object klens can decode straight from protobuf: every
// generated k8s type has a gogo Unmarshal and an embedded ObjectMeta at field 1.
type protoItem[T any] interface {
	*T
	metav1.Object
	Unmarshal([]byte) error
}

// rawSource is what the streaming path needs to issue a List itself: the typed
// group's REST client and the resource name. A fake clientset hands out a nil
// *rest.RESTClient, which is how tests fall back to the typed client.
type rawSource struct {
	client   rest.Interface
	resource string
}

// usable reports whether s points at a real REST client.
func (s rawSource) usable() bool {
	rc, ok := s.client.(*rest.RESTClient)
	return ok && rc != nil
}

// pbMagic prefixes every protobuf body the apiserver writes.
var pbMagic = []byte("k8s\x00")

// errTruncated reports a protobuf body that ends inside a field.
var errTruncated = errors.New("truncated protobuf list body")

// rawPage issues one List request and decodes the body as it streams in. onMeta
// fires as soon as the ListMeta at the head of the body is decoded, before any
// item, so the caller can request the next page while this one decodes.
func rawPage[T any, PT protoItem[T]](ctx context.Context, s rawSource, ns string, o metav1.ListOptions, onMeta func(metav1.ListMeta)) ([]T, metav1.ListMeta, error) {
	body, err := s.client.Get().
		UseProtobufAsDefault().
		NamespaceIfScoped(ns, ns != "").
		Resource(s.resource).
		VersionedParams(&o, scheme.ParameterCodec).
		Stream(ctx)
	if err != nil {
		return nil, metav1.ListMeta{}, err
	}
	defer func() { _ = body.Close() }()
	return decodeList[T, PT](bufio.NewReaderSize(body, 64<<10), o.Limit, onMeta)
}

// decodeList reads a List body: the protobuf envelope (magic + runtime.Unknown,
// whose field 2 holds the encoded List) or, if the server answered JSON, the
// whole body through encoding/json.
func decodeList[T any, PT protoItem[T]](r *bufio.Reader, limit int64, onMeta func(metav1.ListMeta)) ([]T, metav1.ListMeta, error) {
	head, err := r.Peek(len(pbMagic))
	if err != nil || !bytes.Equal(head, pbMagic) {
		return decodeJSONList[T](r, onMeta)
	}
	_, _ = r.Discard(len(pbMagic))
	d := wireReader{r: r}
	var (
		items []T
		meta  metav1.ListMeta
	)
	for {
		field, n, err := d.header()
		if errors.Is(err, io.EOF) {
			return items, meta, nil
		}
		if err != nil {
			return nil, meta, err
		}
		if field != 2 { // runtime.Unknown: 1 typeMeta, 3-4 encoding strings
			if err := d.skip(n); err != nil {
				return nil, meta, err
			}
			continue
		}
		items, meta, err = decodeListFields[T, PT](&d, n, limit, onMeta)
		if err != nil {
			return nil, meta, err
		}
	}
}

// decodeListFields decodes the n bytes of an encoded List: field 1 is ListMeta,
// field 2 one item each. Each item is read into a buffer reused for the next
// one, which is safe because gogo Unmarshal copies every string and byte slice.
func decodeListFields[T any, PT protoItem[T]](d *wireReader, n int, limit int64, onMeta func(metav1.ListMeta)) ([]T, metav1.ListMeta, error) {
	var (
		items []T
		meta  metav1.ListMeta
		buf   []byte
	)
	end := d.off + n
	for d.off < end {
		field, size, err := d.header()
		if err != nil {
			return nil, meta, eofIsTruncation(err)
		}
		if field != 1 && field != 2 {
			if err := d.skip(size); err != nil {
				return nil, meta, err
			}
			continue
		}
		if buf, err = d.read(buf, size); err != nil {
			return nil, meta, err
		}
		if field == 1 {
			if err := meta.Unmarshal(buf); err != nil {
				return nil, meta, err
			}
			// A page handing out a continue token is full: size it once.
			if meta.Continue != "" && limit > 0 && items == nil {
				items = make([]T, 0, limit)
			}
			if onMeta != nil {
				onMeta(meta)
			}
			continue
		}
		items = append(items, *new(T))
		if err := decodeItem[T, PT](&items[len(items)-1], buf); err != nil {
			return nil, meta, err
		}
	}
	if d.off != end {
		return nil, meta, errTruncated
	}
	return items, meta, nil
}

// decodeItem unmarshals one object, minus the fields no view reads (see
// decodeMeta, decodePod). Fields are handed to gogo in contiguous runs, which
// merge exactly as one Unmarshal of the whole message would.
func decodeItem[T any, PT protoItem[T]](obj *T, b []byte) error {
	if p, ok := any(obj).(*corev1.Pod); ok {
		return decodePod(p, b)
	}
	om, ok := any(PT(obj)).(metav1.ObjectMetaAccessor)
	if !ok {
		return PT(obj).Unmarshal(b)
	}
	meta, ok := om.GetObjectMeta().(*metav1.ObjectMeta)
	if !ok {
		return PT(obj).Unmarshal(b)
	}
	return splitFields(b, PT(obj).Unmarshal, isTag1, func(_ uint64, m []byte) error {
		return decodeMeta(meta, m)
	})
}

func isTag1(tag uint64) bool { return tag == 1 }

// decodeMeta drops metadata.managedFields (17): no view reads it, and it is the
// largest part of most objects' metadata.
func decodeMeta(m *metav1.ObjectMeta, b []byte) error {
	return splitFields(b, m.Unmarshal, func(tag uint64) bool { return tag == 17 }, nil)
}

// decodePod is the leanest decode, pods being the largest list by far. Beyond
// managedFields it keeps only env entries with a valueFrom, and of those only
// the valueFrom: unused-config is the one reader of Env and reads nothing else.
func decodePod(p *corev1.Pod, b []byte) error {
	return splitFields(b, p.Unmarshal, func(tag uint64) bool { return tag <= 2 }, func(tag uint64, f []byte) error {
		if tag == 1 {
			return decodeMeta(&p.ObjectMeta, f)
		}
		return decodePodSpec(&p.Spec, f)
	})
}

func decodePodSpec(s *corev1.PodSpec, b []byte) error {
	return splitFields(b, s.Unmarshal, func(tag uint64) bool { return tag == 2 || tag == 20 }, func(tag uint64, f []byte) error {
		list := &s.Containers
		if tag == 20 {
			list = &s.InitContainers
		}
		*list = append(*list, corev1.Container{})
		return decodeContainer(&(*list)[len(*list)-1], f)
	})
}

func decodeContainer(c *corev1.Container, b []byte) error {
	return splitFields(b, c.Unmarshal, func(tag uint64) bool { return tag == 7 }, func(_ uint64, env []byte) error {
		from, err := fieldPayload(env, 3) // EnvVar.valueFrom
		if err != nil || from == nil {
			return err
		}
		src := &corev1.EnvVarSource{}
		if err := src.Unmarshal(from); err != nil {
			return err
		}
		c.Env = append(c.Env, corev1.EnvVar{ValueFrom: src})
		return nil
	})
}

// fieldPayload returns the payload of the last occurrence of tag in b, nil if
// absent.
func fieldPayload(b []byte, tag uint64) ([]byte, error) {
	var found []byte
	for i := 0; i < len(b); {
		key, n := uvarint(b[i:])
		if n <= 0 {
			return nil, errTruncated
		}
		end, payload, err := fieldExtent(b, i+n, key&7)
		if err != nil {
			return nil, err
		}
		if key>>3 == tag {
			found = b[payload:end]
		}
		i = end
	}
	return found, nil
}

// splitFields walks the top-level fields of a message. A field pick selects goes
// to sub with its payload (or is dropped when sub is nil); every maximal run of
// the others goes to run as raw bytes, flushed first so wire order is kept.
func splitFields(b []byte, run func([]byte) error, pick func(tag uint64) bool, sub func(tag uint64, payload []byte) error) error {
	start := 0
	for i := 0; i < len(b); {
		key, n := uvarint(b[i:])
		if n <= 0 {
			return errTruncated
		}
		end, payload, err := fieldExtent(b, i+n, key&7)
		if err != nil {
			return err
		}
		if tag := key >> 3; pick(tag) {
			if start < i {
				if err := run(b[start:i]); err != nil {
					return err
				}
			}
			if sub != nil {
				if err := sub(tag, b[payload:end]); err != nil {
					return err
				}
			}
			start = end
		}
		i = end
	}
	if start < len(b) {
		return run(b[start:])
	}
	return nil
}

// fieldExtent returns where a field whose value starts at i ends, and where its
// payload starts (past the length prefix for a length-delimited field).
func fieldExtent(b []byte, i int, wire uint64) (end, payload int, err error) {
	switch wire {
	case 0:
		_, n := uvarint(b[i:])
		if n <= 0 {
			return 0, 0, errTruncated
		}
		return i + n, i, nil
	case 1:
		end = i + 8
	case 2:
		l, n := uvarint(b[i:])
		if n <= 0 || l > math.MaxInt32 {
			return 0, 0, errTruncated
		}
		if end = i + n + int(l); end > len(b) {
			return 0, 0, errTruncated
		}
		return end, i + n, nil
	case 5:
		end = i + 4
	default:
		return 0, 0, fmt.Errorf("unsupported protobuf wire type %d", wire)
	}
	if end > len(b) {
		return 0, 0, errTruncated
	}
	return end, i, nil
}

// uvarint decodes a protobuf varint; n <= 0 on a truncated or overlong one.
func uvarint(b []byte) (v uint64, n int) {
	for shift := uint(0); n < len(b) && shift < 64; shift += 7 {
		c := b[n]
		n++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, n
		}
	}
	return 0, 0
}

// wireReader reads length-delimited protobuf fields off a stream, counting the
// bytes consumed so a nested message's end can be tracked.
type wireReader struct {
	r   *bufio.Reader
	off int
}

// header reads a field key and, the envelope and List fields being all
// length-delimited, its length. io.EOF only at a clean field boundary.
func (d *wireReader) header() (field uint64, n int, err error) {
	key, err := d.varint()
	if err != nil {
		return 0, 0, err
	}
	if key&7 != 2 {
		return 0, 0, fmt.Errorf("unexpected protobuf wire type %d in list body", key&7)
	}
	l, err := d.varint()
	if err != nil {
		return 0, 0, eofIsTruncation(err)
	}
	if l > math.MaxInt32 {
		return 0, 0, errTruncated
	}
	return key >> 3, int(l), nil
}

func (d *wireReader) varint() (uint64, error) {
	var v uint64
	for shift := uint(0); shift < 64; shift += 7 {
		c, err := d.r.ReadByte()
		if err != nil {
			if shift > 0 {
				return 0, errTruncated
			}
			return 0, err
		}
		d.off++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, nil
		}
	}
	return 0, errTruncated
}

// maxUpfront is the most read allocates on the word of a length prefix alone.
// Above etcd's 1.5 MiB default request limit, so a real object never regrows.
const maxUpfront = 4 << 20

// read fills buf (grown if needed) with the next n bytes. Past maxUpfront it at
// most doubles what already arrived, so a lying length cannot exhaust memory.
func (d *wireReader) read(buf []byte, n int) ([]byte, error) {
	for got := 0; ; {
		if size := got + min(n-got, max(got, maxUpfront)); cap(buf) < size {
			grown := make([]byte, size)
			copy(grown, buf[:got])
			buf = grown
		}
		buf = buf[:min(n, cap(buf))]
		if _, err := io.ReadFull(d.r, buf[got:]); err != nil {
			return nil, eofIsTruncation(err)
		}
		if got = len(buf); got == n {
			d.off += n
			return buf, nil
		}
	}
}

func (d *wireReader) skip(n int) error {
	if _, err := d.r.Discard(n); err != nil {
		return eofIsTruncation(err)
	}
	d.off += n
	return nil
}

func eofIsTruncation(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errTruncated
	}
	return err
}

// decodeJSONList is the fallback for a server that did not answer protobuf.
func decodeJSONList[T any](r io.Reader, onMeta func(metav1.ListMeta)) ([]T, metav1.ListMeta, error) {
	var list struct {
		metav1.ListMeta `json:"metadata"`
		Items           []T `json:"items"`
	}
	if err := json.NewDecoder(r).Decode(&list); err != nil {
		return nil, metav1.ListMeta{}, err
	}
	if onMeta != nil {
		onMeta(list.ListMeta)
	}
	return list.Items, list.ListMeta, nil
}
