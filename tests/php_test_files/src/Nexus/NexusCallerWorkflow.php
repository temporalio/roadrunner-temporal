<?php

declare(strict_types=1);

namespace Temporal\Tests\Nexus;

use Temporal\Internal\Workflow\NexusOperationStub;
use Temporal\Workflow;
use Temporal\Workflow\NexusOperationOptions;
use Temporal\Workflow\WorkflowInterface;
use Temporal\Workflow\WorkflowMethod;

#[WorkflowInterface]
class NexusCallerWorkflow
{
    #[WorkflowMethod(name: 'NexusCallerWorkflow')]
    public function run(string $endpoint, string $operation, string $name): iterable
    {
        $options = NexusOperationOptions::new()
            ->withEndpoint($endpoint)
            ->withScheduleToCloseTimeout(30);

        if ($operation === 'echoHeader') {
            $stub = Workflow::newUntypedNexusOperationStub($options->withService('GreetingService'));
            \assert($stub instanceof NexusOperationStub);

            return yield $stub->execute($operation, [$name], 'string', ['x-custom' => $name]);
        }

        $greeting = Workflow::newNexusServiceStub(GreetingService::class, $options);

        return yield $greeting->{$operation}($name);
    }
}
