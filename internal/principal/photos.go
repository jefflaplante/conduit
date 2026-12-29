package principal

import "context"

type photosKey struct{}

// WithPhotos records whether the member on ctx (set it first, With) may
// send pictures and so has the Image tool: never a guest. Bound to the
// principal like the other switches.
func WithPhotos(ctx context.Context, on bool) context.Context {
	p, _ := From(ctx)
	return context.WithValue(ctx, photosKey{}, sharingSwitch{id: p.ID, on: on})
}

// PhotosEnabled reports whether member p has the Image tool in ctx.
func PhotosEnabled(ctx context.Context, p Principal) bool {
	if ctx == nil {
		return false
	}
	sw, _ := ctx.Value(photosKey{}).(sharingSwitch)
	return sw.on && sw.id == p.ID && p.IsMember()
}
