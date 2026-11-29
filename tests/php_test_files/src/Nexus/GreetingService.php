<?php

declare(strict_types=1);

namespace Temporal\Tests\Nexus;

use Temporal\Client\WorkflowOptions;
use Temporal\Nexus\Attribute\AsyncOperation;
use Temporal\Nexus\Attribute\Operation;
use Temporal\Nexus\Attribute\Service;
use Temporal\Nexus\Exception\ErrorType;
use Temporal\Nexus\Exception\HandlerException;
use Temporal\Nexus\Exception\OperationException;
use Temporal\Nexus\Exception\RetryBehavior;
use Temporal\Nexus\Nexus;
use Temporal\Nexus\WorkflowHandle;

#[Service(name: 'GreetingService')]
class GreetingService
{
    #[Operation]
    public function greet(string $name): string
    {
        return "Hello, {$name}!";
    }

    #[AsyncOperation(output: 'string')]
    public function greetAsync(string $name): WorkflowHandle
    {
        return WorkflowHandle::fromWorkflowMethod(
            GreetingHandlerWorkflow::class,
            WorkflowOptions::new()->withWorkflowId(Nexus::getStartDetails()->requestId),
            $name,
        );
    }

    #[Operation]
    public function fail(string $name): string
    {
        throw OperationException::failed("Cannot greet {$name}");
    }

    #[Operation]
    public function badRequest(string $name): string
    {
        throw HandlerException::create(
            ErrorType::BadRequest,
            "Invalid name: {$name}",
            retryBehavior: RetryBehavior::NonRetryable,
        );
    }

    #[Operation]
    public function cancelOperation(string $name): string
    {
        throw OperationException::canceled("Refused {$name}");
    }

    #[Operation]
    public function echoHeader(string $name): string
    {
        return Nexus::getCurrentOperationContext()->headers->get('x-custom') ?? '';
    }

    #[AsyncOperation(output: 'string')]
    public function waitForCancel(string $name): WorkflowHandle
    {
        return WorkflowHandle::fromWorkflowMethod(
            WaitForCancelWorkflow::class,
            WorkflowOptions::new()->withWorkflowId(Nexus::getStartDetails()->requestId),
            $name,
        );
    }
}
