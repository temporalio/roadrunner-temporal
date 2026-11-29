<?php

declare(strict_types=1);

namespace Temporal\Tests\Activity;

use Temporal\Activity\ActivityInterface;
use Temporal\Activity\ActivityMethod;

#[ActivityInterface(prefix: "ExternalStorageActivity.")]
class ExternalStorageActivity
{
    #[ActivityMethod]
    public function echo(
        string $input
    ): string {
        return 'act:' . $input;
    }
}
