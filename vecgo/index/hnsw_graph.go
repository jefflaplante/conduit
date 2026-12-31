package index

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"

	"github.com/jefflaplante/vecgo/internal/mathutil"
	"github.com/jefflaplante/vecgo/storage"
)

// graphData is the stored form of the graph: who links to whom. The vectors
// are stored by themselves and handed to Unmarshal.
type graphData struct {
	IDs   []string // "" = empty slot
	Links [][][]uint32
}

// Marshal serializes the graph, without the vectors.
func (h *HNSW) Marshal() ([]byte, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	data := graphData{IDs: make([]string, len(h.nodes)), Links: make([][][]uint32, len(h.nodes))}
	for i := range h.nodes {
		data.IDs[i], data.Links[i] = h.nodes[i].id, h.nodes[i].neighbors
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Unmarshal replaces the index with the graph in data over vectors. It fails,
// leaving the index as it was, when the two do not belong together.
func (h *HNSW) Unmarshal(data []byte, vectors []storage.Vector) error {
	var d graphData
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&d); err != nil {
		return err
	}
	if len(d.IDs) != len(d.Links) {
		return errors.New("the graph is damaged")
	}
	byID := make(map[string]storage.Vector, len(vectors))
	for _, v := range vectors {
		if len(v.Embedding) != len(vectors[0].Embedding) {
			return ErrDimensions
		}
		byID[v.ID] = v
	}

	n := &HNSW{nodes: make([]hnswNode, len(d.IDs)), idToIndex: make(map[string]uint32, len(vectors))}
	for i, links := range d.Links {
		if len(links) == 0 {
			n.free = append(n.free, uint32(i))
			continue
		}
		v, ok := byID[d.IDs[i]]
		if _, twice := n.idToIndex[v.ID]; !ok || twice {
			return fmt.Errorf("the graph does not fit the vectors at %q", d.IDs[i])
		}
		n.nodes[i] = hnswNode{id: v.ID, vector: mathutil.Unit(v.Embedding), metadata: v.Metadata, neighbors: links}
		n.idToIndex[v.ID] = uint32(i)
	}
	if len(n.idToIndex) != len(byID) {
		return fmt.Errorf("the graph has %d of %d vectors", len(n.idToIndex), len(byID))
	}
	for i := range n.nodes {
		for level, links := range n.nodes[i].neighbors {
			for _, l := range links {
				if int(l) >= len(n.nodes) || level >= len(n.nodes[l].neighbors) {
					return errors.New("the graph is damaged")
				}
			}
		}
	}
	n.findEntryPoint()

	h.mu.Lock()
	defer h.mu.Unlock()
	h.nodes, h.free, h.idToIndex = n.nodes, n.free, n.idToIndex
	h.entryPoint, h.maxLevel = n.entryPoint, n.maxLevel
	if len(vectors) > 0 {
		h.dims = len(vectors[0].Embedding)
	}
	return nil
}
