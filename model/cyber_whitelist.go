package model

import (
	"context"
	"strconv"
	"strings"
)

type CyberWhitelistUser struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

// FindCyberWhitelistUsers returns only display metadata for existing users.
// An explicit lookup also lets operators identify and remove deleted entries.
func FindCyberWhitelistUsers(ctx context.Context, search string, ids []int) ([]CyberWhitelistUser, error) {
	query := DB.WithContext(ctx).Model(&User{})
	if len(ids) > 0 {
		query = query.Where("id IN ?", ids)
	} else {
		query = query.Limit(30)
		if search != "" {
			name := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(search))
			if id, err := strconv.Atoi(strings.TrimPrefix(search, "#")); err == nil && id > 0 {
				query = query.Where("id = ? OR LOWER(username) LIKE ? ESCAPE '!'", id, "%"+name+"%")
				query = query.Order("id = " + strconv.Itoa(id) + " DESC")
			} else {
				query = query.Where("LOWER(username) LIKE ? ESCAPE '!'", "%"+name+"%")
			}
		}
	}
	rows := make([]CyberWhitelistUser, 0)
	err := query.Select("id", "username").Order("id DESC").Find(&rows).Error
	return rows, err
}
