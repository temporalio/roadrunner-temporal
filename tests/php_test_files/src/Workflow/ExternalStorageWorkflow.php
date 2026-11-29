<?php

declare(strict_types=1);

namespace Temporal\Tests\Workflow;

use Temporal\Activity\ActivityOptions;
use Temporal\Common\RetryOptions;
use Temporal\Workflow;
use Temporal\Workflow\WorkflowMethod;
use Temporal\Tests\Activity\ExternalStorageActivity;

#[Workflow\WorkflowInterface]
class ExternalStorageWorkflow
{
    #[WorkflowMethod(name: 'ExternalStorageWorkflow')]
    public function handler(
        string $input
    ): iterable {
        $activity = Workflow::newActivityStub(
            ExternalStorageActivity::class,
            ActivityOptions::new()
                ->withStartToCloseTimeout(5)
                ->withRetryOptions(
                    RetryOptions::new()->withMaximumAttempts(2)
                )
        );

        $result = yield $activity->echo($input);

        return 'wf:' . $result;
    }
}
