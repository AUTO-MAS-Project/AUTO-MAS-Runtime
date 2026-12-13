package filesystem

import "errors"

// ErrOperationCoordinatorBusy 表示同一安装根已有交接编排器。
var ErrOperationCoordinatorBusy = errors.New("operation coordinator is already held")
