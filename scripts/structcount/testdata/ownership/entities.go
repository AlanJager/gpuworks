// Package ownership is a fixture for the ownership measure: entity types
// whose `// Ownership:` lines are right, wrong, missing or unlisted, next to
// types the measure ignores.
package ownership

// Account is listed as tenant data and says so.
//
// Ownership: tenant.
type Account struct {
	ID   uint   `gorm:"primaryKey"`
	Name string `gorm:"size:64"`
}

// Node is listed as platform data and says so.
//
// Ownership: platform.
type Node struct {
	ID uint `gorm:"primaryKey"`
}

// Session is listed as tenant data but says platform.
//
// Ownership: platform.
type Session struct {
	Hash string `gorm:"primaryKey"`
}

// Token is listed as tenant data and has no ownership line.
type Token struct {
	Hash string `gorm:"primaryKey"`
}

// Orphan is an entity in neither list.
//
// Ownership: tenant.
type Orphan struct {
	ID uint `gorm:"primaryKey"`
}

type (
	// Grouped is listed as platform data, in a grouped declaration.
	//
	// Ownership: platform.
	Grouped struct {
		ID uint `gorm:"primaryKey"`
	}
)

// View has no GORM tag: it is not a table, so it needs no line.
type View struct {
	Name string `json:"name"`
}

// row is unexported: a frozen migration shape, not an entity.
type row struct {
	ID uint `gorm:"primaryKey"`
}
